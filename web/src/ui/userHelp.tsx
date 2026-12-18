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
export const LIMITS_LEAD = 'How large an object this user may upload.';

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
