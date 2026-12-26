import type { BackupRun, Restore } from '../api/client';
import { formatBytes } from '../ui/format';

// The words the Backups page (ADR-0058) says the API's codes in. They word
// what the API answers and decide nothing: what may be done is the API's.

/** Why a backup, a test, a verification or a restore failed, in words, by the contract's class. */
const FAILURE_CLASSES: Record<string, string> = {
  destination_unreachable: 'The destination could not be reached',
  auth: 'The destination refused the credentials',
  tls: "The destination's certificate was not trusted",
  quota: 'The destination is full, or over its quota',
  locked: "The destination's Object Lock refused the change",
  hold_expired: 'The hold on the data ran out before the backup ended',
  kms: 'The key service refused, or could not be reached',
  corrupt: 'What the destination holds failed its check: it is damaged or was changed',
  sse_c: 'Objects encrypted with a key of their owner (SSE-C) cannot be backed up',
  cancelled: 'It was stopped',
  repository: 'The repository at the destination is not one this deployment can use',
  forbidden: 'The one who started it may not do all of it',
  internal: 'An error of the server',
};

/** A failure class in words; one this console does not know, as it is. */
export function classInWords(value: string | undefined): string {
  if (value === undefined || value === '') {
    return '';
  }
  return Object.hasOwn(FAILURE_CLASSES, value) ? (FAILURE_CLASSES[value] ?? value) : value;
}

/** Where a backup stands, in words, and how it is marked. */
export const RUN_STATES: Record<BackupRun['state'], { label: string; badge: string }> = {
  queued: { label: 'Queued', badge: 'text-bg-secondary' },
  running: { label: 'Running', badge: 'text-bg-primary' },
  succeeded: { label: 'Succeeded', badge: 'text-bg-success' },
  failed: { label: 'Failed', badge: 'text-bg-danger' },
  cancelled: { label: 'Stopped', badge: 'text-bg-warning' },
};

/** What a running backup is doing, in words. */
export const RUN_PHASES: Record<string, string> = {
  catalogue: 'listing the objects',
  data: 'copying the data',
  seal: 'sealing the backup',
};

/** Where a restore stands, in words, and how it is marked. */
export const RESTORE_STATES: Record<Restore['state'], { label: string; badge: string }> = {
  running: { label: 'Running', badge: 'text-bg-primary' },
  done: { label: 'Done', badge: 'text-bg-success' },
  partial: { label: 'Partly done', badge: 'text-bg-warning' },
  failed: { label: 'Failed', badge: 'text-bg-danger' },
  cancelled: { label: 'Stopped', badge: 'text-bg-warning' },
};

/** A state this console does not know, as it is. */
export function stateOf<T extends string>(states: Record<T, { label: string; badge: string }>, state: T) {
  return Object.hasOwn(states, state) ? states[state] : { label: state, badge: 'text-bg-secondary' };
}

/** Whether a backup has not ended: it is queued or runs. */
export function isLive(run: BackupRun): boolean {
  return run.state === 'queued' || run.state === 'running';
}

/** How a backup was started, in words. */
export function triggerOf(run: BackupRun): string {
  switch (run.trigger) {
    case 'schedule':
      return 'By the schedule';
    case 'import':
      return `Imported from another deployment, by ${run.initiator}`;
    default:
      return `By hand, by ${run.initiator}`;
  }
}

/** Orders times the API wrote newest first: as instants, since RFC 3339 trims its fractions. */
export function newestFirst(a: string | undefined, b: string | undefined): number {
  return (b === undefined ? 0 : Date.parse(b)) - (a === undefined ? 0 : Date.parse(a));
}

/** The resource of a backup in the audit log, as the server records it. */
export function backupResource(id: string): string {
  return `arn:cactusfs:admin:::backup/${id}`;
}

/** The resource of a restore in the audit log, as the server records it. */
export function restoreResource(id: string): string {
  return `arn:cactusfs:admin:::restore/${id}`;
}

/** A count, or a dash when the API did not say. */
export function countOf(n: number | undefined): string {
  return n === undefined ? '-' : n.toLocaleString('en');
}

/** A size, or a dash when the API did not say. */
export function sizeOf(n: number | undefined): string {
  return n === undefined ? '-' : formatBytes(n);
}

/** What a backup holds and moved, in words. */
export function runAmounts(run: BackupRun): string {
  const s = run.stats;
  const parts = [`${countOf(s.versions)} versions`];
  if (s.delete_markers !== undefined && s.delete_markers > 0) {
    parts.push(`${countOf(s.delete_markers)} delete markers`);
  }
  if (s.config_documents !== undefined && s.config_documents > 0) {
    parts.push(`${countOf(s.config_documents)} configuration documents`);
  }
  parts.push(`${sizeOf(s.bytes_read)} read`);
  if (s.bytes_uploaded !== undefined) {
    parts.push(`${sizeOf(s.bytes_uploaded)} sent`);
  }
  if (s.bytes_reused !== undefined && s.bytes_reused > 0) {
    parts.push(`${sizeOf(s.bytes_reused)} already there`);
  }
  if (s.skipped !== undefined && s.skipped > 0) {
    parts.push(`${countOf(s.skipped)} skipped`);
  }
  return parts.join(', ');
}

/** What a restore wrote and left, in words. */
export function restoreAmounts(r: Pick<Restore, 'stats'>): string {
  const s = r.stats;
  const parts: string[] = [];
  if (s.entities !== undefined && s.entities > 0) {
    parts.push(`${countOf(s.entities)} entities`);
  }
  parts.push(`${countOf(s.versions ?? 0)} versions`, sizeOf(s.bytes ?? 0));
  for (const [n, words] of [
    [s.delete_markers, 'delete markers'],
    [s.skipped, 'skipped'],
    [s.conflicts, 'conflicts'],
    [s.denied, 'not allowed'],
    [s.corrupt, 'damaged'],
    [s.failed, 'failed'],
  ] as const) {
    if (n !== undefined && n > 0) {
      parts.push(`${countOf(n)} ${words}`);
    }
  }
  return parts.join(', ');
}
