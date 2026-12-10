import { ApiError } from '../api/client';

// Changes of a user or a group at the version they were read at (PLAN Goal
// AA): the node makes such a change only while what it stores is still of
// that version, and answers 412 PreconditionFailed otherwise. The console
// decides nothing here - it sends back what it was given, and reads again.

/** The If-Match header of a version; none when the node gave none (a node of an older release). */
export function ifMatch(version: string | undefined): { 'If-Match'?: string } {
  return version === undefined || version === '' ? {} : { 'If-Match': version };
}

/** Whether a change was refused because what it was made from was changed meanwhile. */
export function changedMeanwhile(error: unknown): boolean {
  return error instanceof ApiError && error.problem.status === 412 && error.problem.code === 'PreconditionFailed';
}

/**
 * Reads, then writes from what was read; when another change came between
 * the two, reads again and writes again - at most `tries` times in all, then
 * the refusal is the answer. For a change that keeps what it does not touch
 * (a role given, the rest kept), where reading again is all there is to do.
 */
export async function atVersion<T>(read: () => Promise<T>, write: (current: T) => Promise<void>, tries = 3): Promise<void> {
  for (let attempt = 1; ; attempt += 1) {
    const current = await read();
    try {
      await write(current);
      return;
    } catch (error) {
      if (!changedMeanwhile(error) || attempt >= tries) {
        throw error;
      }
    }
  }
}
