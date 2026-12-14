import { afterEach, describe, expect, it, vi } from 'vitest';

import type { Activity } from '../api/client';
import type { NoticeInput } from '../notices/state';
import { fakeApi, json, problem, refusal, type Call } from '../test/fakeApi';
import { createDeletions, KEYS_PER_REQUEST, type DeletionEvent, type DeletionsEngine } from './engine';

// The deletions by themselves: no screen, no React. A deletion runs on the
// server (PLAN Goal AG); the engine starts it, asks how it stands and can
// stop it. The requests are real promises through the client.

/** Waits, by the real clock, until something is so. */
async function until(what: () => boolean, said = 'what was waited for'): Promise<void> {
  for (let turn = 0; turn < 1000; turn += 1) {
    if (what()) {
      return;
    }
    await new Promise<void>((resolve) => {
      setTimeout(resolve, 1);
    });
  }
  throw new Error(`${said} never came`);
}

let engine: DeletionsEngine | null = null;
afterEach(() => {
  engine?.dispose();
  engine = null;
});

/** An activity as the server answers it. */
function activityOf(id: string, more: Partial<Activity> = {}): Activity {
  return {
    id,
    node: 'node-a',
    kind: 'delete-keys',
    bucket: 'photos',
    initiator: { user: 'alice', via: 'console' },
    state: 'running',
    created_at: '2026-12-13T10:00:00Z',
    total: 0,
    listed: 0,
    deleted: 0,
    failed: 0,
    skipped: 0,
    refusals: [],
    threads: 1,
    connections: 0,
    bytes: 0,
    bytes_total: -1,
    may_cancel: true,
    ...more,
  };
}

/** A server that deletes at once every key it is asked to: each start is done when it is first asked about. */
function server() {
  const started: { keys?: string[]; all?: boolean }[] = [];
  const activities = new Map<string, Activity>();
  const api = fakeApi({
    'POST /buckets/photos/deletions': (call: Call) => {
      const body = JSON.parse(call.body) as { keys?: string[]; all?: boolean };
      started.push(body);
      const n = body.keys?.length ?? 0;
      const a = activityOf(`a${String(started.length)}`, { total: n, listed: n });
      activities.set(a.id, a);
      return json(202, a);
    },
    'GET /activities/*': (call: Call) => {
      const a = activities.get(call.path.split('/')[2] ?? '');
      if (a === undefined) {
        return problem(404, 'No such entity');
      }
      if (a.state === 'running') {
        a.state = 'done';
        a.deleted = a.listed;
      }
      return json(200, a);
    },
  });
  return { api, started, activities };
}

describe('the deletions engine', () => {
  it(`starts the keys in requests of at most ${String(KEYS_PER_REQUEST)}, one after the other, and adds up what they did`, async () => {
    const { api, started } = server();
    const notices: NoticeInput[] = [];
    const events: DeletionEvent[] = [];
    engine = createDeletions((n) => notices.push(n), { pollMs: 1 });
    engine.listen((event) => events.push(event));
    const keys = Array.from({ length: KEYS_PER_REQUEST * 2 + 500 }, (_, i) => `k${String(i)}`);
    engine.deleteKeys('photos', keys);
    await until(() => notices.length === 1, 'the notice');

    expect(started.map((body) => body.keys?.length)).toEqual([KEYS_PER_REQUEST, KEYS_PER_REQUEST, 500]);
    expect(started.flatMap((body) => body.keys)).toEqual(keys);
    expect(notices[0]?.title).toBe(`Deleted 2 500 objects from photos`);
    expect(engine.getState().deletions[0]).toMatchObject({ deleted: 2500, refused: 0, notBegun: 0, running: false });
    // Every key is known gone: a screen that lists them leaves them out.
    const settled = events.find((event) => event.type === 'settled');
    expect(settled?.type === 'settled' ? settled.keys : undefined).toEqual(keys);
    expect(api.callsTo('DELETE', '/buckets/photos/object')).toHaveLength(0);
  });

  it('says why it could not start, and starts nothing more', async () => {
    const api = fakeApi({
      'POST /buckets/photos/deletions': () => refusal(429, 'TooManyRequests', 'Too many requests at once'),
    });
    const notices: NoticeInput[] = [];
    engine = createDeletions((n) => notices.push(n), { pollMs: 1 });
    engine.deleteKeys('photos', Array.from({ length: KEYS_PER_REQUEST + 1 }, (_, i) => `k${String(i)}`));
    await until(() => notices.length === 1, 'the notice');
    expect(api.callsTo('POST', '/buckets/photos/deletions')).toHaveLength(1);
    expect(notices[0]?.detail).toContain('As many deletions of yours are under way as may be');
    expect(engine.busy()).toBe(false);
  });

  it('stops on the server a deletion cancelled before the server had answered its start', async () => {
    let answer: () => void = () => undefined;
    const held = new Promise<void>((resolve) => {
      answer = resolve;
    });
    const a = activityOf('a1', { total: 3, listed: 3 });
    const api = fakeApi({
      'POST /buckets/photos/deletions': () => json(202, a),
      'POST /activities/*': () => {
        a.state = 'cancelled';
        a.skipped = 3;
        return json(202, a);
      },
      'GET /activities/*': () => json(200, a),
    });
    const notices: NoticeInput[] = [];
    engine = createDeletions((n) => notices.push(n), { pollMs: 1 });
    // The start is held on its way back.
    const inner = globalThis.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const response = await inner(input, init);
      if (String(input instanceof Request ? input.url : input).endsWith('/deletions')) {
        await held;
      }
      return response;
    });
    const id = engine.deleteKeys('photos', ['x', 'y', 'z']);
    await until(() => api.callsTo('POST', '/buckets/photos/deletions').length === 1);
    engine.cancel(id);
    answer();
    await until(() => notices.length === 1, 'the notice');
    expect(api.callsTo('POST', '/activities/a1/cancel')).toHaveLength(1);
    expect(notices[0]?.title).toBe('The deletion from photos was cancelled: 0 objects deleted, 3 not begun');
  });

  it("follows again the user's own console deletions running on the server, and no one else's", async () => {
    const mine = activityOf('mine', { kind: 'delete-all', total: -1, listed: 4, deleted: 2 });
    const viaKey = activityOf('key', { initiator: { user: 'alice', access_key_id: 'AK', via: 'api-key' } });
    const theirs = activityOf('theirs', { initiator: { user: 'bob', via: 'console' } });
    const api = fakeApi({
      'GET /activities': () => json(200, { nodes: [], unreachable: [], activities: [mine, viaKey, theirs] }),
      'GET /activities/*': (call: Call) => json(200, call.path.endsWith('/mine') ? mine : theirs),
    });
    engine = createDeletions(() => undefined, { pollMs: 1, user: 'alice' });
    const current = engine;
    await until(() => current.getState().deletions.length === 1, 'the deletion picked up');
    expect(api.callsTo('GET', '/activities')[0]?.query.get('state')).toBe('running');
    await until(() => current.getState().deletions[0]?.deleted === 2, 'its progress');
    expect(current.getState().deletions[0]).toMatchObject({ bucket: 'photos', kind: 'all', running: true });
    expect(api.calls.some((call) => call.path === '/activities/theirs' || call.path === '/activities/key')).toBe(false);
  });

  it('stops asking when the console goes away; the server goes on', async () => {
    const { api } = server();
    engine = createDeletions(() => undefined, { pollMs: 1 });
    engine.deleteAll('photos');
    await until(() => api.callsTo('POST', '/buckets/photos/deletions').length === 1);
    engine.dispose();
    engine = null;
    const asked = api.calls.length;
    await new Promise<void>((resolve) => {
      setTimeout(resolve, 30);
    });
    expect(api.calls.length).toBeLessThanOrEqual(asked + 1);
    expect(api.calls.some((call) => call.path.endsWith('/cancel'))).toBe(false);
  });
});
