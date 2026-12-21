import { useCallback, type ReactNode } from 'react';

import { api, unwrap, type Problem } from '../api/client';
import { routeHref } from '../router';
import { useLoad } from './hooks';
import { formatSize, parseSize, sizeFieldOf, type SizeUnit } from './size';
import { SizeHint, SizeInput, type SizeText, type StoredSize } from './SizeInput';
import { OWNED_NOT_STOPPED } from './transforms';

// What the user forms say under their fields (PLAN AN.1): the same words on
// the form that makes a user and on the one that changes one.

/** What is said under the roles of a user. */
export const ROLES_HELP = 'What the user may do. Built-in roles come with CactusFS.';

/** What is said under the groups of a user. */
export const GROUPS_HELP = 'The user also gets the roles of every group they are in.';

/** What the groups picker says when there are no groups at all, with where to make one. */
export function NoGroups() {
  return (
    <>
      No groups yet. <a href={routeHref(['groups'])}>Create a group</a> to give several users the same roles.
    </>
  );
}

/** The lead of the Limits section of a user (PLAN AM.7). */
export const LIMITS_LEAD = 'How large an object this user may upload, and how much they may send by email.';

/**
 * What is said of a 503 to a user saved or made with an upload limit
 * (ADR-0046): a member of the deployment is of a release without upload
 * limits, or the change could not be committed now. Nothing was changed.
 */
export const LIMIT_BELOW_LEVEL_13 =
  'Upload limits can be set once every node of the deployment is of a release that has them (metadata level 13), and the change could be committed now. Nothing was changed: finish the upgrade, or try again in a moment.';

/** Says LIMIT_BELOW_LEVEL_13 of a 503 that is not the OwnedNotStopped of a save that was made. */
export function explainLimitUnavailable(problem: Problem): string | undefined {
  return problem.status === 503 && problem.code !== OWNED_NOT_STOPPED ? LIMIT_BELOW_LEVEL_13 : undefined;
}

/**
 * The deployment's default upload limit (`GET /settings/uploads`), or
 * undefined while it is read or when it cannot be: a caller who may not read
 * it (403), a node of a release without upload limits (404 or 503). The user
 * forms then say "the deployment's default" without a figure.
 */
export function useDefaultUploadLimit(): number | undefined {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/settings/uploads', { signal })), []);
  const loaded = useLoad(load);
  return loaded.data?.default_max_upload_bytes;
}

/** The deployment's default as the user forms name it: "the deployment's default (5 TiB)". */
export function defaultLimitWords(defaultBytes: number | undefined): string {
  return defaultBytes === undefined ? "the deployment's default" : `the deployment's default (${formatSize(defaultBytes)})`;
}

/** An empty size field, in GiB. */
export const NO_SIZE: SizeText = { text: '', unit: 'GiB' satisfies SizeUnit };

/** The size field of a user's own limit, for the bytes they have; empty for none. */
export function sizeTextOf(bytes: number | undefined): SizeText {
  if (bytes === undefined || bytes <= 0) {
    return NO_SIZE;
  }
  const { text, unit } = sizeFieldOf(bytes);
  return { text, unit };
}

/**
 * The bytes a user's limit field asks for: 0 when it is empty (the default
 * holds), `saved` when it is as it began (so that a limit shown rounded is
 * not changed by a save of something else), and otherwise what parseSize
 * reads, which throws the rule when it is not a size.
 */
export function limitBytesOf(value: SizeText, initial: SizeText, saved: number): number {
  if (value.text.trim() === '') {
    return 0;
  }
  if (value.text === initial.text && value.unit === initial.unit) {
    return saved;
  }
  return parseSize(value.text, value.unit);
}

interface MaxUploadFieldProps {
  /** The id of the amount; its help is `${id}-help`. */
  id: string;
  value: SizeText;
  onChange: (value: SizeText) => void;
  /** The deployment's default, when it could be read. */
  defaultBytes: number | undefined;
  /** What is said first under the field. */
  help: string;
  /** The user's own limit the field began from, when they have one. */
  stored?: StoredSize;
  /** Anything beside the field, such as "Use the default". */
  children?: ReactNode;
  disabled?: boolean;
}

/**
 * The "Max upload size" field of a user (PLAN AM.7): an amount and a unit,
 * the deployment's default as the placeholder, and under it what it means
 * and the exact bytes typed. Which limits may be set is the API's to decide.
 */
export function MaxUploadField({
  id,
  value,
  onChange,
  defaultBytes,
  help,
  stored,
  children,
  disabled,
}: MaxUploadFieldProps) {
  return (
    <div className="field">
      <label className="field-label" htmlFor={id}>
        Max upload size
      </label>
      <div className="size-field-row">
        <SizeInput
          id={id}
          name="max_upload_bytes"
          value={value}
          onChange={onChange}
          stored={stored}
          placeholder={defaultBytes === undefined ? "The deployment's default" : `Default: ${formatSize(defaultBytes)}`}
          describedBy={`${id}-help`}
          unitLabel="Unit of the max upload size"
          disabled={disabled}
        />
        {children}
      </div>
      <div id={`${id}-help`} className="form-text">
        {help} 1 byte to 5 TiB, above or below the default; one upload through the console is at most 5 GiB.
        <SizeHint value={value} stored={stored} />
      </div>
    </div>
  );
}

/**
 * What is said of a 503 to a user saved or made with a limit of sending by
 * email (ADR-0053): a member of the deployment is of a release without them.
 */
export const SHARE_LIMIT_BELOW_LEVEL_17 =
  'Limits of sending by email can be set once every node of the deployment is of a release that has them (metadata level 17), and the change could be committed now. Nothing was changed: finish the upgrade, or try again in a moment.';

/** Says SHARE_LIMIT_BELOW_LEVEL_17 of a 503 that is not the OwnedNotStopped of a save that was made. */
export function explainShareLimitUnavailable(problem: Problem): string | undefined {
  return problem.status === 503 && problem.code !== OWNED_NOT_STOPPED ? SHARE_LIMIT_BELOW_LEVEL_17 : undefined;
}

/** The deployment's settings of sending by email, when the caller may read them; undefined otherwise. */
export interface SharingDefaults {
  maxObjectBytes: number;
  maxSharesPerDay: number;
}

/**
 * The deployment's limits of sending by email (`GET /settings/sharing`), the
 * defaults a user without their own has; undefined while they are read or
 * when they cannot be (403, an older release). The forms then say "the
 * deployment's default" without a figure.
 */
export function useSharingDefaults(): SharingDefaults | undefined {
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/settings/sharing', { signal })), []);
  const loaded = useLoad(load);
  const data = loaded.data;
  return data === undefined ? undefined : { maxObjectBytes: data.max_object_bytes, maxSharesPerDay: data.max_shares_per_day };
}

/** What is said of a count of files a day that is not a whole number above 0. */
export const PER_DAY_RULE = 'Files sent by email a day is a whole number above 0.';

/**
 * The count a user's "files a day" field asks for: 0 when it is empty (the
 * default holds); a whole number above 0 otherwise, or an Error that says
 * so. The upper bound is the API's to judge.
 */
export function perDayOf(text: string): number {
  const trimmed = text.trim();
  if (trimmed === '') {
    return 0;
  }
  const n = /^\d{1,9}$/.test(trimmed) ? Number(trimmed) : 0;
  if (n < 1) {
    throw new Error(PER_DAY_RULE);
  }
  return n;
}

interface ShareLimitFieldsProps {
  /** The id the two fields' ids begin with. */
  id: string;
  size: SizeText;
  onSize: (value: SizeText) => void;
  perDay: string;
  onPerDay: (value: string) => void;
  /** The deployment's settings, when they could be read. */
  defaults: SharingDefaults | undefined;
  /** The user's own largest file the size field began from, when they have one. */
  stored?: StoredSize;
  /** The user's own count, when they have one: said under the field. */
  savedPerDay?: number;
  /** Shows "Use the default" beside each field. */
  resettable?: boolean;
}

/**
 * The two limits of sending by email of a user (Albie, 2026-12-21, ADR-0053):
 * the largest file and how many files a day. Empty, the deployment's setting
 * holds; either may be above or below it. Which values may be set is the
 * API's to decide.
 */
export function ShareLimitFields({ id, size, onSize, perDay, onPerDay, defaults, stored, savedPerDay, resettable }: ShareLimitFieldsProps) {
  const sizeDefault = defaults === undefined ? "the deployment's default" : `the deployment's default (${formatSize(defaults.maxObjectBytes)})`;
  const dayDefault = defaults === undefined ? "the deployment's default" : `the deployment's default (${String(defaults.maxSharesPerDay)})`;
  return (
    <>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-share-bytes`}>
          Largest file sent by email
        </label>
        <div className="size-field-row">
          <SizeInput
            id={`${id}-share-bytes`}
            name="max_share_bytes"
            value={size}
            onChange={onSize}
            stored={stored}
            placeholder={defaults === undefined ? "The deployment's default" : `Default: ${formatSize(defaults.maxObjectBytes)}`}
            describedBy={`${id}-share-bytes-help`}
            unitLabel="Unit of the largest file sent by email"
          />
          {resettable === true ? (
            <button
              type="button"
              className="btn btn-outline-secondary"
              disabled={size.text === ''}
              aria-label="Use the default largest file sent by email"
              title="Take away this user's own limit: the deployment's setting holds once saved"
              onClick={() => {
                onSize(NO_SIZE);
              }}
            >
              <i className="bi bi-arrow-counterclockwise" aria-hidden="true" /> <span className="btn-text">Use the default</span>
            </button>
          ) : null}
        </div>
        <div id={`${id}-share-bytes-help`} className="form-text">
          {stored === undefined
            ? `Optional. Leave empty for ${sizeDefault}.`
            : `Their own limit, ${formatSize(stored.bytes)}, holds instead of ${sizeDefault}. Empty, the default holds.`}{' '}
          1 byte to 64 GiB, above or below the default.
          <SizeHint value={size} stored={stored} />
        </div>
      </div>
      <div className="field">
        <label className="field-label" htmlFor={`${id}-share-day`}>
          Files sent by email a day
        </label>
        <div className="size-field-row">
          <input
            id={`${id}-share-day`}
            className="form-control"
            name="max_shares_per_day"
            inputMode="numeric"
            autoComplete="off"
            placeholder={defaults === undefined ? "The deployment's default" : `Default: ${String(defaults.maxSharesPerDay)}`}
            aria-describedby={`${id}-share-day-help`}
            value={perDay}
            onChange={(event) => {
              onPerDay(event.target.value);
            }}
          />
          {resettable === true ? (
            <button
              type="button"
              className="btn btn-outline-secondary"
              disabled={perDay === ''}
              aria-label="Use the default files sent by email a day"
              title="Take away this user's own count: the deployment's setting holds once saved"
              onClick={() => {
                onPerDay('');
              }}
            >
              <i className="bi bi-arrow-counterclockwise" aria-hidden="true" /> <span className="btn-text">Use the default</span>
            </button>
          ) : null}
        </div>
        <div id={`${id}-share-day-help`} className="form-text">
          {savedPerDay === undefined || savedPerDay <= 0
            ? `Optional. Leave empty for ${dayDefault}.`
            : `Their own count, ${String(savedPerDay)}, holds instead of ${dayDefault}. Empty, the default holds.`}{' '}
          1 to 1000 in 24 hours, above or below the default.
        </div>
      </div>
    </>
  );
}
