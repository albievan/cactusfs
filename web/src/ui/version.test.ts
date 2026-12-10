import { describe, expect, it } from 'vitest';

import { ApiError } from '../api/client';
import { atVersion, changedMeanwhile, ifMatch } from './version';

function refused(status: number, code: string): ApiError {
  return new ApiError({ type: 'about:blank', title: 'x', status, code, request_id: 'r' });
}

describe('changes at a version (PLAN Goal AA)', () => {
  it('sends the version given, and none when there is none', () => {
    expect(ifMatch('v-1')).toEqual({ 'If-Match': 'v-1' });
    expect(ifMatch(undefined)).toEqual({});
    expect(ifMatch('')).toEqual({});
  });

  it('reads again when another change came between, at most three times', async () => {
    let reads = 0;
    let writes = 0;
    await atVersion(
      async () => {
        reads += 1;
        return reads;
      },
      async (read) => {
        writes += 1;
        if (read < 2) {
          throw refused(412, 'PreconditionFailed');
        }
      },
    );
    expect([reads, writes]).toEqual([2, 2]);

    let tries = 0;
    await expect(
      atVersion(
        async () => 0,
        async () => {
          tries += 1;
          throw refused(412, 'PreconditionFailed');
        },
      ),
    ).rejects.toSatisfy(changedMeanwhile);
    expect(tries).toBe(3);
  });

  it('does not try again for any other refusal', async () => {
    let tries = 0;
    await expect(
      atVersion(
        async () => 0,
        async () => {
          tries += 1;
          throw refused(403, 'AccessDenied');
        },
      ),
    ).rejects.toBeInstanceOf(ApiError);
    expect(tries).toBe(1);
  });
});
