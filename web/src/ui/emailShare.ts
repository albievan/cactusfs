import { useCallback } from 'react';

import { api, ApiError, isCsrfRefusal, unwrap, type EmailSharingAvailability, type EmailShareStatus } from '../api/client';
import { useLoad } from './hooks';
import { reasonOf } from './reason';
import { formatSize } from './size';

// Sending a file by email (PLAN AT.12 to AT.14, ADR-0051), as the console
// words it. Who may send what, whether a password, a code or a one-time
// password is right, and how long anything lasts are the API's to decide:
// this file only puts its answers into plain words. It holds no React
// component.

/**
 * Whether this deployment sends files by email now, as `GET
 * /email-shares/availability` says it; undefined until it is known, and
 * when it could not be asked - a node of an older release, say - so that
 * no Email button is offered then.
 */
export function useEmailSharing(): EmailSharingAvailability | undefined {
  const load = useCallback(
    (signal: AbortSignal) => unwrap(api.GET('/email-shares/availability', { signal })),
    [],
  );
  return useLoad(load).data;
}

/** The same problem with a title in plain words; the API's own words stay as the detail, with its request ID. */
export function worded(error: unknown, title: string): ApiError | Error {
  if (error instanceof ApiError) {
    return new ApiError({ ...error.problem, title }, error.replayed, error.staleTokens, error.retryAfter);
  }
  return new Error(title, { cause: error });
}

/** "in 5 minutes", "in 30 seconds", or "later", from the API's Retry-After. */
export function tryAgainIn(error: ApiError): string {
  const seconds = error.retryAfter;
  if (seconds === undefined) {
    return 'later';
  }
  if (seconds >= 90) {
    const minutes = Math.ceil(seconds / 60);
    return `in ${String(minutes)} minutes`;
  }
  return seconds === 1 ? 'in 1 second' : `in ${String(seconds)} seconds`;
}

/** What is said of a 503 to any step of sending: sharing is off, mail is not set up, or an upgrade is under way. */
export const SHARING_UNAVAILABLE =
  'Sending files by email is not available right now: it was turned off under Settings › Sharing, email is not set up, or the deployment is being upgraded.';

/** The longest message to a recipient, as the API's contract has it. */
export const MAX_MESSAGE_CHARACTERS = 1000;

/** What is said of a request that never reached the server, or whose answer was lost. */
const NOT_REACHED = 'The server could not be reached. Check your connection and try again.';

/** The account has no email address to send a security code to: said before a code is asked for, and of a 400 `NoEmailAddress`. */
export const NO_EMAIL_ADDRESS =
  'Your account has no email address to send the security code to. Ask an administrator to add one to your user.';

/**
 * Why a security code was not sent (`POST /email-shares/codes`), in plain
 * words, by the problem's code: `ShareSseCNotSupported`, `NoEmailAddress`
 * and `NoLocalPassword`; `InvalidArgument` for a request that is not well
 * formed.
 */
export function codeProblem(error: unknown, maxObjectBytes?: number): ApiError | Error {
  if (!(error instanceof ApiError)) {
    return worded(error, NOT_REACHED);
  }
  switch (error.problem.status) {
    case 400:
      switch (error.problem.code) {
        case 'ShareSseCNotSupported':
          return worded(
            error,
            'This file is encrypted with a key of its owner’s (SSE-C). The server cannot read it, so it cannot be sent by email.',
          );
        case 'NoEmailAddress':
          return worded(error, NO_EMAIL_ADDRESS);
        case 'NoLocalPassword':
          return worded(
            error,
            'Only users who sign in with a password of this deployment can send files by email. Your account has none.',
          );
        default:
          return worded(error, 'This file cannot be sent by email: the request was not accepted.');
      }
    case 403:
      return isCsrfRefusal(error)
        ? error
        : worded(
            error,
            'You may not send this file by email. Ask an administrator for the right to share it by email (s3:ShareByEmail) and to read it.',
          );
    case 404:
      return worded(error, 'The file is not there any more: it may have been deleted or replaced.');
    case 413:
      return worded(
        error,
        maxObjectBytes === undefined
          ? 'This file is larger than the largest file that can be sent by email.'
          : `This file is larger than the largest file that can be sent by email (${formatSize(maxObjectBytes)}).`,
      );
    case 429:
      return worded(
        error,
        `Too many security codes were asked for, or too many wrong codes were typed. Try again ${tryAgainIn(error)}.`,
      );
    case 503:
      return worded(error, SHARING_UNAVAILABLE);
    default:
      return worded(error, `The security code could not be sent: ${reasonOf(error, 'the request failed')}.`);
  }
}

/**
 * Why a file was not sent (`POST /email-shares`), in plain words. A wrong
 * password, a wrong code, and a request the API does not know or that is
 * another user's - purged after a day, say - are one answer of the API
 * (403), and are one here; a new code is the way on from any of them.
 */
export function sendProblem(error: unknown): ApiError | Error {
  if (!(error instanceof ApiError)) {
    return worded(error, NOT_REACHED);
  }
  switch (error.problem.status) {
    case 400:
      return worded(
        error,
        `Check the destination email address and the message: one of them was not accepted. A message is plain text of at most ${String(MAX_MESSAGE_CHARACTERS)} characters.`,
      );
    case 401:
      return worded(error, 'Your session has ended - after too many wrong passwords, or for another reason. Nothing was sent.');
    case 403:
      return isCsrfRefusal(error)
        ? error
        : worded(
            error,
            'The password or the security code is not right. Check both and try again, or ask for a new code. Too many wrong passwords end your session, and five wrong codes cancel the code.',
          );
    case 410:
      return worded(
        error,
        'This security code can no longer be used: it was used already, it has expired, or it was cancelled after wrong attempts. Ask for a new code.',
      );
    case 429:
      return worded(
        error,
        `Too many attempts, or as many files as you may send in a day. Try again ${tryAgainIn(error)}. Nothing was sent.`,
      );
    case 503:
      return worded(error, SHARING_UNAVAILABLE);
    default:
      return worded(error, `The file could not be sent: ${reasonOf(error, 'the request failed')}.`);
  }
}

/** Whether a send was refused because the code can no longer be used: a new one is to be asked for. */
export function codeGone(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 410;
}

/** How each status of a share is said in a list. */
export const STATUS_LABELS: Record<EmailShareStatus, string> = {
  preparing: 'Preparing',
  sent: 'Sent',
  downloaded: 'Downloaded',
  expired: 'Expired',
  voided: 'Voided',
  revoked: 'Revoked',
  failed: 'Failed',
};

/** The colour of each status's badge: live ones green, the one download blue, failures red, the rest grey. */
export const STATUS_BADGES: Record<EmailShareStatus, string> = {
  preparing: 'text-bg-warning',
  sent: 'text-bg-success',
  downloaded: 'text-bg-primary',
  expired: 'text-bg-secondary',
  voided: 'text-bg-danger',
  revoked: 'text-bg-secondary',
  failed: 'text-bg-danger',
};

/** The statuses of a share, in the order they come. */
export const STATUSES: readonly EmailShareStatus[] = ['preparing', 'sent', 'downloaded', 'expired', 'voided', 'revoked', 'failed'];

/** Why a share was voided, in plain words. */
export const VOID_REASONS: Record<'wrong-passwords' | 'sender-not-allowed' | 'source-deleted', string> = {
  'wrong-passwords': 'too many wrong one-time passwords',
  'sender-not-allowed': 'the sender may no longer send the file',
  'source-deleted': 'the file was deleted before it was downloaded',
};

/** "60 minutes", "1 hour", "24 hours", "90 minutes". */
export function formatMinutes(minutes: number): string {
  if (minutes % 60 === 0) {
    const hours = minutes / 60;
    return hours === 1 ? '1 hour' : `${String(hours)} hours`;
  }
  return minutes === 1 ? '1 minute' : `${String(minutes)} minutes`;
}
