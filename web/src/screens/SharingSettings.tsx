import { useCallback, useId, useState, type FormEvent } from 'react';

import { api, ApiError, isCsrfRefusal, unwrap, type Problem, type SharingSettings } from '../api/client';
import { formatMinutes } from '../ui/emailShare';
import { formatExactBytes } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, LoadFailure, olderNode, onCode, refused, Said } from '../ui/sections';
import { formatSize, parseSize } from '../ui/size';
import { SizeHint, SizeInput, type SizeText } from '../ui/SizeInput';
import { sizeTextOf } from '../ui/userHelp';

/** What is said while a member of the deployment is of a release before sending files by email (503). */
export const SHARING_BELOW_LEVEL_16 =
  'Sending files by email comes once every node of the deployment is of a release that has it (metadata level 16). Until then these settings can be neither read nor changed: finish the upgrade, then come back.';

/** The bounds of each setting, as the API keeps them (ADR-0051 item 10); the API checks them as well. */
export const SHARING_RULES =
  'A link works 5 to 1440 minutes (24 hours); the largest file is 1 byte to 64 GiB; a user may send 1 to 1000 files a day; records are kept 1 to 3650 days.';

const SETTINGS_ON_AN_OLDER_NODE = olderNode('The settings of sharing are');

/** The largest file that can be sent, as the API allows it: 64 GiB. */
const MOST_OBJECT_BYTES = 64 * 1024 ** 3;

/** Whether a problem is the 503 of a deployment below level 16, or of metadata that cannot be read now. */
function unavailable(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 503;
}

/**
 * Settings › Sharing (PLAN AT.14, ADR-0051 item 10): whether files can be
 * sent by email, how long a link works, the largest file, how many files a
 * user may send a day and how long the record of an ended share is kept -
 * for the whole deployment. Shown to whoever may read it
 * (`admin:GetSharingSettings`), changed by whoever may
 * (`admin:PutSharingSettings`): a change the API refuses with 403 makes the
 * card read-only and says why. The API decides every share; this page only
 * sets what it decides by.
 */
export function SharingSettingsCard() {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/settings/sharing', { signal })), []);
  const loaded = useLoad(load);
  return (
    <>
      <p className="page-trail text-body-secondary">Settings</p>
      <h1 id="sharing-settings">Sharing</h1>
      <p className="text-body-secondary">
        Sending a file by email: the recipient gets a one-time link and, in a second email, a one-time password that
        opens the download and the encrypted ZIP file. The link works for one download, until it expires. Email must be
        set up under Settings › Email.
      </p>
      <section className="card card-body panel" aria-labelledby="sharing-settings">
        {loaded.data === undefined && loaded.loading ? (
          <Loading />
        ) : loaded.data === undefined && refused(loaded.error) ? (
          <p className="bucket-facts-note">You may not read the settings of sharing.</p>
        ) : loaded.data === undefined && unavailable(loaded.error) ? (
          <p className="bucket-facts-note">{SHARING_BELOW_LEVEL_16}</p>
        ) : loaded.data === undefined ? (
          <LoadFailure
            error={loaded.error}
            explain={SETTINGS_ON_AN_OLDER_NODE}
            onRetry={loaded.reload}
            what="the settings of sharing"
          />
        ) : (
          <SharingForm saved={loaded.data} />
        )}
      </section>
    </>
  );
}

/** A whole number from what was typed, or NaN when it is not one. */
function wholeOf(text: string): number {
  return /^\d{1,9}$/.test(text.trim()) ? Number(text.trim()) : Number.NaN;
}

/** The settings as saved, and the form that changes them. */
function SharingForm({ saved }: { saved: SharingSettings }) {
  const id = useId();
  const action = useAction();
  const [current, setCurrent] = useState(saved);
  const [enabled, setEnabled] = useState(saved.enabled);
  const [minutes, setMinutes] = useState(String(saved.link_ttl_minutes));
  const [shownSize, setShownSize] = useState<SizeText>(() => sizeTextOf(saved.max_object_bytes));
  const [size, setSize] = useState<SizeText>(shownSize);
  const [perDay, setPerDay] = useState(String(saved.max_shares_per_day));
  const [retention, setRetention] = useState(String(saved.record_retention_days));
  const [said, setSaid] = useState<string | null>(null);
  // Set once the API refused a change with 403 - not for the CSRF token,
  // which the console asks again for: from then on the settings are shown,
  // not offered for change.
  const [readOnly, setReadOnly] = useState(false);

  const explain = firstOf(
    SETTINGS_ON_AN_OLDER_NODE,
    onCode('InvalidArgument', SHARING_RULES),
    (problem: Problem) => (problem.status === 503 ? SHARING_BELOW_LEVEL_16 : undefined),
  );

  const save = (event: FormEvent) => {
    event.preventDefault();
    let body: SharingSettings;
    try {
      const maxObjectBytes =
        size.text === shownSize.text && size.unit === shownSize.unit ? current.max_object_bytes : parseSize(size.text, size.unit);
      body = {
        enabled,
        link_ttl_minutes: wholeOf(minutes),
        max_object_bytes: maxObjectBytes,
        max_shares_per_day: wholeOf(perDay),
        record_retention_days: wholeOf(retention),
      };
      // Only what is no number at all is held back here; the bounds are the API's.
      if (Number.isNaN(body.link_ttl_minutes) || Number.isNaN(body.max_shares_per_day) || Number.isNaN(body.record_retention_days)) {
        throw new Error(SHARING_RULES);
      }
    } catch {
      // What is not a number, or not a size, is said with the rules.
      action.fail(new Error(SHARING_RULES));
      return;
    }
    setSaid(null);
    void action.run(async () => {
      try {
        const now = await unwrap(api.PUT('/settings/sharing', { body }));
        setCurrent(now);
        setEnabled(now.enabled);
        setMinutes(String(now.link_ttl_minutes));
        const nowShown = sizeTextOf(now.max_object_bytes);
        setShownSize(nowShown);
        setSize(nowShown);
        setPerDay(String(now.max_shares_per_day));
        setRetention(String(now.record_retention_days));
        setSaid(
          now.enabled
            ? `Saved: files of up to ${formatSize(now.max_object_bytes)} can be sent by email; a link works for ${formatMinutes(now.link_ttl_minutes)}.`
            : 'Saved: files cannot be sent by email. Links sent before work until they expire.',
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
            <dt>Sending files by email</dt>
            <dd>{current.enabled ? 'On' : 'Off'}</dd>
          </div>
          <div>
            <dt>Link expiry</dt>
            <dd>{formatMinutes(current.link_ttl_minutes)}</dd>
          </div>
          <div>
            <dt>Largest file</dt>
            <dd title={formatExactBytes(current.max_object_bytes)}>{formatSize(current.max_object_bytes)}</dd>
          </div>
          <div>
            <dt>Files per user a day</dt>
            <dd>{current.max_shares_per_day}</dd>
          </div>
          <div>
            <dt>Records kept</dt>
            <dd>{current.record_retention_days} days</dd>
          </div>
        </dl>
        <p className="bucket-facts-note">
          You may not change the settings of sharing (it needs admin:PutSharingSettings): they are shown, not offered for
          change.
        </p>
        <ProblemNotice error={action.error} explain={explain} />
      </>
    );
  }

  const stored = { initial: shownSize, bytes: current.max_object_bytes };
  return (
    <form className="form-grid form-grid-top" onSubmit={save} noValidate aria-label="Settings of sharing">
      <div className="field field-full">
        <div className="form-check form-switch">
          <input
            id={`${id}-enabled`}
            className="form-check-input"
            type="checkbox"
            role="switch"
            name="enabled"
            checked={enabled}
            disabled={action.busy}
            onChange={(event) => {
              setEnabled(event.target.checked);
            }}
          />
          <label className="form-check-label" htmlFor={`${id}-enabled`}>
            Allow sending files by email
          </label>
        </div>
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-minutes`}>
          Link expiry (minutes)
        </label>
        <input
          id={`${id}-minutes`}
          className="form-control"
          name="link_ttl_minutes"
          type="number"
          inputMode="numeric"
          min={5}
          max={1440}
          step={1}
          aria-describedby={`${id}-minutes-hint`}
          disabled={action.busy}
          value={minutes}
          onChange={(event) => {
            setMinutes(event.target.value);
          }}
        />
        <p id={`${id}-minutes-hint`} className="form-hint">
          5 to 1440 minutes (24 hours); 60 unless set. Applies to links sent from now on.
        </p>
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-size`}>
          Largest file
        </label>
        <SizeInput
          id={`${id}-size`}
          name="max_object_bytes"
          value={size}
          onChange={setSize}
          stored={stored}
          describedBy={`${id}-size-hint`}
          unitLabel="Unit of the largest file"
          disabled={action.busy}
        />
        <p id={`${id}-size-hint`} className="form-hint">
          {`1 byte to ${formatSize(MOST_OBJECT_BYTES)}; 2 GiB unless set. The default of every user without their own, set on the user's page.`}
          <SizeHint value={size} stored={stored} />
        </p>
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-per-day`}>
          Files per user a day
        </label>
        <input
          id={`${id}-per-day`}
          className="form-control"
          name="max_shares_per_day"
          type="number"
          inputMode="numeric"
          min={1}
          max={1000}
          step={1}
          aria-describedby={`${id}-per-day-hint`}
          disabled={action.busy}
          value={perDay}
          onChange={(event) => {
            setPerDay(event.target.value);
          }}
        />
        <p id={`${id}-per-day-hint`} className="form-hint">
          1 to 1000 in any 24 hours; 20 unless set. The default of every user without their own, set on the user's page.
        </p>
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-retention`}>
          Keep records (days)
        </label>
        <input
          id={`${id}-retention`}
          className="form-control"
          name="record_retention_days"
          type="number"
          inputMode="numeric"
          min={1}
          max={3650}
          step={1}
          aria-describedby={`${id}-retention-hint`}
          disabled={action.busy}
          value={retention}
          onChange={(event) => {
            setRetention(event.target.value);
          }}
        />
        <p id={`${id}-retention-hint`} className="form-hint">
          1 to 3650 days after a share ends; 90 unless set. The audit log keeps every step for ever.
        </p>
      </div>
      <div className="field-full">
        <ProblemNotice error={action.error} explain={explain} />
        <Said text={said} />
      </div>
      <div className="form-actions d-flex flex-wrap gap-2">
        <button type="submit" className="btn btn-primary" disabled={action.busy} title="Save the settings of sharing">
          <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save</span>
        </button>
      </div>
    </form>
  );
}
