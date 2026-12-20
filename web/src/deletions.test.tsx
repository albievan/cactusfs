import { File as NodeFile } from 'node:buffer';

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import type { Activity } from './api/client';
import { App } from './App';
import { DeletionsProvider } from './deletions/DeletionsProvider';
import { NoticesProvider } from './notices/NoticesProvider';
import { BEGAN_MEANWHILE, DeleteAll } from './screens/DeleteAll';
import { ObjectsScreen } from './screens/ObjectsScreen';
import { ActivityBar } from './ui/ActivityBar';
import { UploadsProvider } from './uploads/UploadsProvider';
import {
  CSRF_TOKEN,
  json,
  noContent,
  problem,
  refusal,
  SERVER,
  signedIn,
  tooManyAttempts,
  wrongPassword,
  type Handler,
} from './test/fakeApi';

// A bucket's details on its page, and "Delete all" behind the password: the
// password judged by the server before anything is deleted; the deletion
// started on the server (PLAN Goal AG), which walks the bucket and deletes,
// and followed from the console - refusals counted with their reasons, a
// kill that stops what has not begun, a deletion that goes on when another
// screen is shown, when the page is left and when the user signs out.
// "Delete selected" is started on the server the same way.

const CREATED = '2026-10-01T00:00:00Z';
const PASSWORD = 'correct horse battery staple';
const NEW_CSRF = 'csrf-after-the-password';

/** The keys k0001, k0002 … up to `count`, in the order the API lists them. */
function keysOf(count: number, from = 1): string[] {
  return Array.from({ length: count }, (_, i) => `k${String(from + i).padStart(4, '0')}`);
}

interface UsageAnswer {
  object_count: number;
  total_size: number;
  complete: boolean;
  exact: boolean;
  versions?: number;
  stored_bytes?: number;
  upload_bytes?: number;
}

/** A usage the metadata store keeps: exact. */
function exactUsage(count: number, size = count * 10): UsageAnswer {
  return { object_count: count, total_size: size, complete: true, exact: true, versions: count, stored_bytes: size, upload_bytes: 0 };
}

/** A deletion as the fake server runs it: its activity, and the keys it has still to delete. */
interface FakeActivity {
  bucket: FakeBucket;
  activity: Activity;
  pending: string[];
}

/** Every deletion the fake servers of the test started, by ID: each test has a server of its own. */
const fakeActivities = new Map<string, FakeActivity>();
let fakeActivityCount = 0;
afterEach(() => {
  fakeActivities.clear();
  fakeActivityCount = 0;
});

/**
 * A bucket the fake API keeps: it lists its keys in name order, a page of
 * `limit` at a time after `continuation_token` - as the API does - and runs
 * the deletions started on it as the server does (PLAN Goal AG): each time
 * the console asks how one stands it has deleted `step` more keys, unless
 * `paused`; a key in `locked` is refused as Object Lock refuses it, and with
 * `listingFails` the walk stops after that many keys, as a listing that
 * cannot be read stops it.
 */
interface FakeBucket {
  name: string;
  held: Set<string>;
  locked: Set<string>;
  routes: Record<string, Handler>;
  /** The bodies of the deletions started, in order. */
  started: { keys?: string[]; all?: boolean }[];
  step: number;
  paused: boolean;
  listingFails?: number;
}

/** Moves a deletion of the fake server on by its bucket's step. */
function advance(run: FakeActivity) {
  const { bucket, activity, pending } = run;
  if (activity.state !== 'running' || bucket.paused) {
    return;
  }
  const all = activity.kind === 'delete-all';
  for (let n = 0; n < bucket.step && pending.length > 0; n += 1) {
    if (all && bucket.listingFails !== undefined && activity.listed >= bucket.listingFails) {
      activity.state = 'failed';
      activity.stop_reason = 'the bucket could not be listed: the store was unavailable';
      activity.skipped = activity.listed - activity.deleted - activity.failed;
      activity.threads = 0;
      return;
    }
    const key = pending.shift() ?? '';
    if (all) {
      activity.listed += 1;
    }
    if (bucket.locked.has(key)) {
      activity.failed += 1;
      const reason = activity.refusals.find((r) => r.reason === 'the object is locked');
      if (reason === undefined) {
        activity.refusals.push({ reason: 'the object is locked', count: 1 });
      } else {
        reason.count += 1;
      }
    } else {
      bucket.held.delete(key);
      activity.deleted += 1;
    }
  }
  activity.threads = pending.length > 0 ? 4 : 0;
  if (pending.length === 0) {
    activity.state = 'done';
    activity.total = activity.listed;
  }
}

/** The routes of the fake server's activities, shared by every bucket: an activity names its bucket. */
const activityRoutes: Record<string, Handler> = {
  'GET /activities': () =>
    json(200, {
      nodes: [],
      unreachable: [],
      activities: [...fakeActivities.values()].filter((run) => run.activity.state === 'running').map((run) => run.activity),
    }),
  'POST /activities/*': (call) => {
    const run = fakeActivities.get(call.path.split('/')[2] ?? '');
    if (run === undefined || !call.path.endsWith('/cancel')) {
      return problem(404, 'No such entity');
    }
    const { activity } = run;
    if (activity.state === 'running') {
      activity.state = 'cancelled';
      activity.skipped = activity.listed - activity.deleted - activity.failed;
      activity.stop_reason = 'stopped by user/alice';
      activity.cancelled_by = 'user/alice';
      activity.threads = 0;
      activity.may_cancel = false;
    }
    return json(202, activity);
  },
  'GET /activities/*': (call) => {
    const run = fakeActivities.get(call.path.split('/')[2] ?? '');
    if (run === undefined) {
      return problem(404, 'No such entity');
    }
    advance(run);
    return json(200, run.activity);
  },
};

function fakeBucket(name: string, keys: string[], usage: () => Response = () => json(200, exactUsage(keys.length))): FakeBucket {
  const bucket: FakeBucket = {
    name,
    held: new Set(keys),
    locked: new Set(),
    started: [],
    step: Number.POSITIVE_INFINITY,
    paused: false,
    routes: {
      ...activityRoutes,
      [`GET /buckets/${name}/objects`]: (call) => {
        const limit = Number(call.query.get('limit') ?? '200');
        const after = call.query.get('continuation_token') ?? '';
        const rest = [...bucket.held].sort().filter((key) => key > after);
        const page = rest.slice(0, limit);
        const truncated = rest.length > limit;
        return json(200, {
          objects: page.map((key) => ({ key, size: 10, etag: '"e"', last_modified: CREATED })),
          common_prefixes: [],
          truncated,
          access_included: false,
          next_continuation_token: truncated ? page.at(-1) : undefined,
        });
      },
      [`DELETE /buckets/${name}/object`]: (call) => {
        const key = call.query.get('key') ?? '';
        if (bucket.locked.has(key)) {
          return problem(403, 'Access denied', 'The object is under Object Lock.');
        }
        bucket.held.delete(key);
        return noContent();
      },
      [`POST /buckets/${name}/deletions`]: (call) => {
        const body = JSON.parse(call.body) as { keys?: string[]; all?: boolean };
        bucket.started.push(body);
        fakeActivityCount += 1;
        const all = body.all === true;
        const pending = all ? [...bucket.held].sort() : [...(body.keys ?? [])];
        const activity: Activity = {
          id: `activity-${String(fakeActivityCount)}`,
          node: 'node-a',
          kind: all ? 'delete-all' : 'delete-keys',
          bucket: name,
          initiator: { user: 'alice', via: 'console' },
          state: 'running',
          created_at: CREATED,
          total: all ? -1 : pending.length,
          listed: all ? 0 : pending.length,
          deleted: 0,
          failed: 0,
          skipped: 0,
          refusals: [],
          threads: 4,
          connections: 0,
          bytes: 0,
          bytes_total: -1,
          may_cancel: true,
        };
        fakeActivities.set(activity.id, { bucket, activity, pending });
        return json(202, activity);
      },
      [`GET /buckets/${name}/usage`]: usage,
    },
  };
  return bucket;
}

/** The list of buckets, with the details of each as the API tells them. */
function bucketList(...names: string[]): Record<string, Handler> {
  return {
    'GET /buckets': () =>
      json(
        200,
        names.map((name) => ({
          name,
          created_at: CREATED,
          details: { access_included: false, policy_included: false },
        })),
      ),
  };
}

/**
 * The server's check of the password: right, it gives the session a new CSRF
 * token - and `accepted` is told, the moment the server has done so.
 */
function passwordCheck(answer?: () => Response, accepted?: () => void): Record<string, Handler> {
  return {
    'POST /session/unlock': (call) => {
      if (answer !== undefined) {
        return answer();
      }
      const body = JSON.parse(call.body) as { password?: unknown };
      if (body.password !== PASSWORD) {
        return wrongPassword();
      }
      accepted?.();
      return json(200, { user: 'alice', csrf_token: NEW_CSRF, expires_at: '2026-10-15T12:00:00Z', server: SERVER });
    },
  };
}

/**
 * The tokens of the session as the server holds them: the CSRF token of
 * signedIn until the password is accepted, NEW_CSRF from then on. A request
 * with the token of before is answered 401, as the API answers the token it
 * replaced.
 */
function tokens() {
  let current = CSRF_TOKEN;
  return {
    accepted: () => {
      current = NEW_CSRF;
    },
    guard:
      (handler: Handler): Handler =>
      (call) =>
        call.headers.get('X-CSRF-Token') === current ? handler(call) : refusal(401, 'InvalidCredentials', 'Not signed in'),
  };
}

/**
 * Holds the answer to the next check of the password on its way back: the
 * server has carried it out, the console does not know yet. The checks
 * after it pass.
 */
function holdPasswordAnswer() {
  let first = true;
  let letGo: () => void = () => undefined;
  let reached = false;
  const answer = globalThis.fetch;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (first && new URL(request.url).pathname.endsWith('/session/unlock')) {
      first = false;
      const response = await answer(request);
      reached = true;
      await new Promise<void>((resolve) => {
        letGo = resolve;
      });
      return response;
    }
    return answer(request);
  });
  return {
    /** Whether the server has carried the check out. */
    reached: () => reached,
    release: () => {
      letGo();
    },
  };
}

/** How often the console asks how a deletion stands, in the tests that follow one step by step. */
const QUICK_POLL = 5;

/**
 * The page of a bucket as the console shows it - beneath its notices, its
 * uploads and its deletions, with the activity bar above it - asking every
 * QUICK_POLL ms how a deletion stands, not every POLL_MS.
 */
async function openBucketQuickly(bucket = 'photos') {
  render(
    <NoticesProvider>
      <UploadsProvider>
        <DeletionsProvider pollMs={QUICK_POLL}>
          <ActivityBar />
          <ObjectsScreen bucket={bucket} prefix="" passwordSession />
        </DeletionsProvider>
      </UploadsProvider>
    </NoticesProvider>,
  );
  await screen.findByRole('heading', { name: bucket, level: 1 });
}

/** Lets the promises and timers of the moment run, by the real clock. */
function settle(ms = 30): Promise<void> {
  return new Promise((resolve) => {
    setTimeout(resolve, ms);
  });
}

/** The bar. */
function activity() {
  return within(screen.getByRole('region', { name: 'Activity' }));
}

/** The line of the bar, as it is shown. */
function summary(): string {
  return document.querySelector('.activitybar-text')?.textContent ?? '';
}

/** Opens the notices of the bar, unless they are open. */
function openNotices() {
  if (activity().queryByRole('group', { name: 'Notices' }) === null) {
    fireEvent.click(activity().getByRole('button', { name: /^Notices: / }));
  }
  return within(activity().getByRole('group', { name: 'Notices' }));
}

/** The titles of the notices, newest first: the notices are opened to read them. */
function noticeTitles(): string[] {
  openNotices();
  return Array.from(document.querySelectorAll('.activitybar-notice-title')).map((title) => title.textContent);
}

/** The details of the bucket, as a name and its value each: unfolded first, as a bucket's page opens them folded. */
function facts(): Record<string, string> {
  const toggle = screen.getByRole('button', { name: 'Bucket details' });
  if (toggle.getAttribute('aria-expanded') === 'false') {
    fireEvent.click(toggle);
  }
  const region = screen.getByRole('region', { name: 'Bucket details' });
  const out: Record<string, string> = {};
  for (const term of within(region).getAllByRole('term')) {
    out[term.textContent] = term.nextElementSibling?.textContent ?? '';
  }
  return out;
}

/** Opens the question of "Delete all". */
async function askDeleteAll() {
  fireEvent.click(await screen.findByRole('button', { name: 'Delete all' }));
  return screen.getByRole('dialog', { name: /^Delete every object of / });
}

/** Types the password into the question and sends it. */
function deleteAllWith(password: string) {
  const dialog = screen.getByRole('dialog', { name: /^Delete every object of / });
  fireEvent.change(within(dialog).getByLabelText('Your password'), { target: { value: password } });
  fireEvent.submit(within(dialog).getByRole('button', { name: 'Delete every object' }).closest('form') as HTMLFormElement);
}

async function openBucket(bucket = 'photos') {
  window.location.hash = `#/buckets/${bucket}`;
  render(<App />);
  await screen.findByRole('heading', { name: bucket, level: 1 });
}

describe("a bucket's details on its page", () => {
  it('shows what the API tells of the bucket, in the units of the bucket grid', async () => {
    signedIn({
      'GET /buckets': () =>
        json(200, [
          {
            name: 'photos',
            created_at: CREATED,
            details: {
              access_included: true,
              created_by: 'user/alice',
              activity: {
                uploads: [{ at: '2026-10-14T10:00:00Z', by: 'user/bob', key: 'a.txt' }],
                downloads: [{ at: '2026-10-14T11:00:00Z', by: 'user/carol', key: 'b.txt', presigned: true }],
              },
              policy_included: true,
              policy: { statements: 2, open_to_anyone: false },
            },
          },
        ]),
      ...fakeBucket('photos', ['a.txt'], () =>
        json(200, {
          object_count: 1234,
          total_size: 5_000_000_000,
          complete: true,
          exact: true,
          versions: 1500,
          stored_bytes: 6_000_000_000,
          upload_bytes: 250_000_000,
        }),
      ).routes,
    });
    await openBucket();

    await waitFor(() => {
      expect(facts().Objects).toBe('1,234');
    });
    const shown = facts();
    expect(shown['Storage used']).toBe('5.00 GB');
    expect(shown.Versions).toBe('1,500 current and older, delete markers among them');
    expect(shown['All versions']).toBe('6.00 GB');
    expect(shown['Uploads in progress']).toBe('0.25 GB in parts of multipart uploads not completed');
    expect(shown.Created).toBe(new Date(CREATED).toLocaleString());
    expect(shown['Created by']).toBe('user/alice');
    expect(shown.Policy).toBe('2 statements');
    expect(shown['Last upload']).toContain('user/bob');
    expect(shown['Last upload']).toContain('a.txt');
    expect(shown['Last download']).toContain('user/carol');
    expect(shown['Last download']).toContain('presigned URL');
    // An exact count says nothing of being otherwise.
    expect(screen.queryByText(/not exact/)).toBeNull();
  });

  it('says "at least" and "not exact" of a count made for the request, never an exact figure', async () => {
    signedIn({
      ...bucketList('photos'),
      ...fakeBucket('photos', ['a.txt'], () =>
        json(200, { object_count: 100000, total_size: 2_500_000_000, complete: false, exact: false }),
      ).routes,
    });
    await openBucket();

    await waitFor(() => {
      expect(facts().Objects).toBe('≥ at least 100,000 (not exact)');
    });
    expect(facts()['Storage used']).toBe('≥ at least 2.50 GB (not exact)');
    // What only an exact count tells is not shown at all.
    expect(facts().Versions).toBeUndefined();
    expect(facts()['Uploads in progress']).toBeUndefined();
    // Neither who made it nor its policy: the list did not include them for this caller.
    expect(facts()['Created by']).toBeUndefined();
    expect(facts().Policy).toBeUndefined();
    expect(screen.getByText(/they are not exact, and the count stopped at its bound/)).toBeDefined();
  });

  it('says "not exact" of a count from the index that reached the end', async () => {
    signedIn({
      ...bucketList('photos'),
      ...fakeBucket('photos', ['a.txt'], () => json(200, { object_count: 42, total_size: 420, complete: true, exact: false })).routes,
    });
    await openBucket();

    await waitFor(() => {
      expect(facts().Objects).toBe('42 (not exact)');
    });
    expect(facts()['Storage used']).toBe('< 0.01 GB (not exact)');
  });

  it('folds away and unfolds, says how much the bucket holds while folded, and remembers it for the viewer', async () => {
    signedIn({
      ...bucketList('photos'),
      ...fakeBucket('photos', ['a.txt'], () => json(200, { object_count: 42, total_size: 420, complete: true, exact: false })).routes,
    });
    await openBucket();

    // A bucket's page opens its details folded (Albie, 2026-12-12).
    const toggle = await screen.findByRole('button', { name: 'Bucket details' });
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    const body = document.getElementById(toggle.getAttribute('aria-controls') ?? '');
    expect(body?.hidden).toBe(true);
    expect(screen.queryAllByRole('term')).toHaveLength(0);
    expect(await screen.findByText('42 objects · < 0.01 GB (not exact)')).toBeTruthy();

    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(body?.hidden).toBe(false);
    expect(facts().Objects).toBe('42 (not exact)');

    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(body?.hidden).toBe(true);
  });

  it('opens folded every time a bucket is browsed to, whatever was unfolded before', async () => {
    signedIn({
      ...bucketList('photos'),
      ...fakeBucket('photos', ['a.txt'], () => json(200, { object_count: 1, total_size: 420, complete: true, exact: true })).routes,
    });
    await openBucket();

    const toggle = await screen.findByRole('button', { name: 'Bucket details' });
    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    // Away to the list of buckets, and back.
    window.location.hash = '#/buckets';
    await screen.findByRole('heading', { name: 'Buckets', level: 1 });
    window.location.hash = '#/buckets/photos';
    await screen.findByRole('heading', { name: 'photos', level: 1 });
    const again = await screen.findByRole('button', { name: 'Bucket details' });
    expect(again.getAttribute('aria-expanded')).toBe('false');
    expect(await screen.findByText('1 object · < 0.01 GB')).toBeTruthy();
  });

  it('says, folded, that a count the caller may not see is not visible', async () => {
    signedIn({
      ...bucketList('photos'),
      ...fakeBucket('photos', ['a.txt'], () => problem(403, 'Access denied')).routes,
    });
    await openBucket();

    await waitFor(() => {
      expect(document.querySelector('.bucket-details-summary')?.textContent).toBe('not visible to you');
    });
    expect(screen.getByRole('button', { name: 'Bucket details' }).getAttribute('aria-expanded')).toBe('false');
  });

  it('shows the details folded, and unfolds them, when the browser refuses its storage', async () => {
    // Only the local storage is refused: the session's own storage, which
    // holds its CSRF token, works as it does.
    const real = Object.getOwnPropertyDescriptor(window, 'localStorage');
    Object.defineProperty(window, 'localStorage', {
      configurable: true,
      get() {
        throw new Error('storage refused');
      },
    });
    try {
      signedIn({
        ...bucketList('photos'),
        ...fakeBucket('photos', ['a.txt'], () => json(200, { object_count: 3, total_size: 420, complete: true, exact: true })).routes,
      });
      await openBucket();

      // Nothing is kept in it any more: the details open folded and unfold all the same.
      const toggle = await screen.findByRole('button', { name: 'Bucket details' });
      expect(toggle.getAttribute('aria-expanded')).toBe('false');
      expect(await screen.findByText('3 objects · < 0.01 GB')).toBeTruthy();
      fireEvent.click(toggle);
      expect(toggle.getAttribute('aria-expanded')).toBe('true');
    } finally {
      if (real === undefined) {
        Reflect.deleteProperty(window, 'localStorage');
      } else {
        Object.defineProperty(window, 'localStorage', real);
      }
    }
  });

  it('says a figure the caller may not see is not visible, never 0', async () => {
    signedIn({
      'GET /buckets': () => problem(403, 'Access denied'),
      ...fakeBucket('photos', ['a.txt'], () => problem(403, 'Access denied')).routes,
    });
    await openBucket();

    await waitFor(() => {
      expect(facts().Objects).toBe('not visible to you');
    });
    expect(facts()['Storage used']).toBe('not visible to you');
    expect(facts().Created).toBe('not visible to you');
    const region = screen.getByRole('region', { name: 'Bucket details' });
    expect(region.textContent).not.toMatch(/\b0\b/);
    // A refusal of a part of the page is no failure of the page.
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('is read again when an upload into the bucket is over, and when a deletion of its objects is', async () => {
    const photos = fakeBucket('photos', ['a.txt', 'b.txt']);
    const api = signedIn({
      ...bucketList('photos'),
      ...photos.routes,
      'PUT /buckets/photos/object': (call) =>
        json(200, {
          bucket: 'photos',
          key: call.query.get('key'),
          size: 1,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        }),
    });
    await openBucket();
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/usage')).toHaveLength(1);
    });
    expect(api.callsTo('GET', '/buckets')).toHaveLength(1);

    const file = new NodeFile(['x'], 'c.txt', { type: 'text/plain' });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [file] } });
    fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/usage')).toHaveLength(2);
    });
    expect(api.callsTo('GET', '/buckets')).toHaveLength(2);

    fireEvent.click(await screen.findByLabelText('Select a.txt'));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/usage')).toHaveLength(3);
    });
    expect(api.callsTo('GET', '/buckets')).toHaveLength(3);
  });
});

describe('"Delete all"', () => {
  it('is not there for an empty bucket', async () => {
    signedIn({ ...bucketList('empty'), ...fakeBucket('empty', []).routes });
    await openBucket('empty');
    await screen.findByText('There is nothing here.');
    await waitFor(() => {
      expect(facts().Objects).toBe('0');
    });
    expect(screen.queryByRole('button', { name: 'Delete all' })).toBeNull();
  });

  it('is not offered to an API key', async () => {
    signedIn({
      'GET /session': () => json(200, { kind: 'user', via: 'api_key', access_key_id: 'AKEXAMPLE', server: SERVER }),
      ...bucketList('photos'),
      ...fakeBucket('photos', ['a.txt']).routes,
    });
    await openBucket();
    await screen.findByLabelText('Select a.txt');
    await waitFor(() => {
      expect(facts().Objects).toBe('1');
    });
    expect(screen.getByRole('button', { name: 'Delete selected' })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Delete all' })).toBeNull();
  });

  it('says what will happen, in words that cannot be mistaken, and asks for the password and nothing else', async () => {
    signedIn({
      ...bucketList('photos'),
      ...fakeBucket('photos', ['a.txt'], () =>
        json(200, { object_count: 5000, total_size: 50000, complete: false, exact: false }),
      ).routes,
    });
    await openBucket();
    await waitFor(() => {
      expect(facts().Objects).toContain('5,000');
    });

    const dialog = await askDeleteAll();
    const text = dialog.textContent;
    expect(text).toContain('Every object of the bucket photos is deleted');
    expect(text).toContain('not only those on this page or under this folder');
    expect(text).toContain('It holds at least 5,000 objects');
    expect(text).toContain('If the bucket keeps versions, its versions are kept: each object gets a delete marker');
    expect(text).toContain('Versions under Object Lock are not removed');
    // The password of whoever is signed in, and no name.
    const field = within(dialog).getByLabelText('Your password') as HTMLInputElement;
    expect(field.type).toBe('password');
    expect(field.getAttribute('autocomplete')).toBe('current-password');
    expect(within(dialog).queryAllByRole('textbox')).toHaveLength(0);
    expect(document.activeElement).toBe(field);

    // Cancel leaves the bucket as it is.
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('says how many from an exact count', async () => {
    signedIn({ ...bucketList('photos'), ...fakeBucket('photos', keysOf(3)).routes });
    await openBucket();
    await waitFor(() => {
      expect(facts().Objects).toBe('3');
    });
    expect((await askDeleteAll()).textContent).toContain('It holds 3 objects.');
  });

  it.each([
    // The first wrong password of the session: four more end it.
    [
      'a wrong password',
      () => wrongPassword(),
      'The password is wrong. Nothing was deleted. 4 more wrong passwords end your session.',
    ],
    ['too many attempts', () => tooManyAttempts(), 'Too many attempts - try again in a few minutes. Nothing was deleted.'],
  ])('deletes nothing at %s, and says so', async (_, answer, said) => {
    const photos = fakeBucket('photos', keysOf(5));
    const api = signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck(answer) });
    await openBucket();
    await askDeleteAll();
    deleteAllWith('not the password');

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(said);
    await settle();
    expect(api.callsTo('POST', '/session/unlock')).toHaveLength(1);
    expect(photos.started).toEqual([]);
    expect(photos.held.size).toBe(5);
    // The field is empty, and the password is nowhere in the page.
    const field = screen.getByLabelText('Your password') as HTMLInputElement;
    expect(field.value).toBe('');
    expect(document.body.innerHTML).not.toContain('not the password');
    expect(screen.getByRole('dialog', { name: /^Delete every object of / })).toBeDefined();
  });

  it('deletes nothing when the session has ended, and the console signs out', async () => {
    const photos = fakeBucket('photos', keysOf(5));
    signedIn({
      ...bucketList('photos'),
      ...photos.routes,
      ...passwordCheck(() => refusal(401, 'InvalidCredentials', 'Not signed in')),
    });
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);

    expect(await screen.findByRole('heading', { name: 'Sign in', level: 1 })).toBeDefined();
    await settle();
    expect(photos.started).toEqual([]);
    expect(photos.held.size).toBe(5);
    expect(document.body.innerHTML).not.toContain(PASSWORD);
  });

  it('checks the password on the server first, then has the server delete every object', async () => {
    const keys = keysOf(12);
    const photos = fakeBucket('photos', keys);
    const api = signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucket();
    await waitFor(() => {
      expect(facts().Objects).toBe('12');
    });
    await askDeleteAll();
    deleteAllWith(PASSWORD);

    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted every object of photos: 12 objects');
    });
    expect(photos.held.size).toBe(0);
    // The password went first, and once; then one request started it all,
    // with the tokens the server gave for the password - no object is
    // deleted by the console itself.
    const unlockAt = api.calls.findIndex((call) => call.method === 'POST' && call.path === '/session/unlock');
    const startAt = api.calls.findIndex((call) => call.method === 'POST' && call.path === '/buckets/photos/deletions');
    expect(unlockAt).toBeGreaterThanOrEqual(0);
    expect(unlockAt).toBeLessThan(startAt);
    expect(api.callsTo('POST', '/session/unlock')).toHaveLength(1);
    expect(photos.started).toEqual([{ all: true }]);
    expect(api.callsTo('POST', '/buckets/photos/deletions')[0]?.headers.get('X-CSRF-Token')).toBe(NEW_CSRF);
    expect(api.callsTo('DELETE', '/buckets/photos/object')).toHaveLength(0);
  });

  it('removes every sub-bucket too once every object is deleted, only when that is ticked (PLAN Goal AW)', async () => {
    const keys = keysOf(12);
    const photos = fakeBucket('photos', keys);
    const removals: unknown[] = [];
    signedIn({
      ...bucketList('photos'),
      ...photos.routes,
      ...passwordCheck(),
      'POST /buckets/photos/subbucket-removals': (call) => {
        removals.push(JSON.parse(call.body));
        return json(200, {
          results: [{ path: 'north', outcome: 'kept', reason: 'not_empty', removed: 1 }],
          removed: 3,
          kept: 1,
          truncated: false,
        });
      },
    });
    await openBucket();
    await waitFor(() => {
      expect(facts().Objects).toBe('12');
    });
    // Ticked and put aside, it is not ticked when asked again.
    let dialog = await askDeleteAll();
    fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Remove every sub-bucket too' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    dialog = await askDeleteAll();
    const box = within(dialog).getByRole('checkbox', { name: 'Remove every sub-bucket too' }) as HTMLInputElement;
    expect(box.checked).toBe(false);
    fireEvent.click(box);
    deleteAllWith(PASSWORD);

    await waitFor(() => {
      expect(noticeTitles().some((title) => title.endsWith('Deleted every object of photos: 12 objects, and 3 sub-buckets'))).toBe(true);
    });
    expect(removals).toEqual([{ all: true }]);
    expect(photos.started).toEqual([{ all: true }]);
    expect(openNotices().getByText(/3 sub-buckets removed; 1 kept: it still holds objects/)).toBeDefined();
  });

  it('counts a refusal with the reason the server gives', async () => {
    const keys = keysOf(10);
    const photos = fakeBucket('photos', keys);
    photos.locked.add('k0003');
    photos.locked.add('k0007');
    signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);

    await waitFor(() => {
      expect(noticeTitles()).toContain('Not done: Deleted 8 of 10 objects from photos: 2 not deleted');
    });
    expect([...photos.held]).toEqual(['k0003', 'k0007']);
    const notices = openNotices();
    expect(notices.getByText(/Not deleted: the object is locked \(2 objects\)/)).toBeDefined();
    // The screen says it as well, while it is shown.
    expect(screen.getAllByRole('alert').some((alert) => alert.textContent.includes('2 not deleted'))).toBe(true);
  });

  it('says how far the server is, in the bar and on the page', async () => {
    const photos = fakeBucket('photos', keysOf(30));
    photos.step = 10;
    photos.paused = true;
    signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucketQuickly();
    await waitFor(() => {
      expect(facts().Objects).toBe('30');
    });
    await askDeleteAll();
    deleteAllWith(PASSWORD);

    await waitFor(() => {
      expect(summary()).toBe('Deleting 0 of 30 from photos');
    });
    // The keyboard went from the question to the progress of what it began.
    expect(document.activeElement).toBe(
      within(screen.getByRole('region', { name: 'Objects' })).getByRole('button', { name: 'Cancel deletion' }),
    );
    // Disabled while it runs.
    expect((screen.getByRole('button', { name: 'Delete all' }) as HTMLButtonElement).disabled).toBe(true);

    photos.paused = false;
    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted every object of photos: 30 objects');
    });
    expect(photos.held.size).toBe(0);
    expect(summary()).toBe('No uploads in progress');
  });

  it('is killed on the server: what it has not reached is not deleted', async () => {
    const photos = fakeBucket('photos', keysOf(20));
    photos.step = 8;
    signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucketQuickly();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(photos.held.size).toBeLessThan(20);
    });
    photos.paused = true;
    await settle(20);

    fireEvent.click(activity().getByRole('button', { name: 'Cancel deletion' }));
    const left = photos.held.size;
    // The server had listed only what it had deleted: what it had not
    // reached is not counted as begun, and is still there.
    await waitFor(() => {
      expect(noticeTitles()).toContain(`Note: The deletion from photos was cancelled: ${String(20 - left)} objects deleted`);
    });
    expect(photos.held.size).toBe(left);
    expect(left).toBeGreaterThan(0);
  });

  it('goes on when another screen is opened, and says how it ended', async () => {
    const photos = fakeBucket('photos', keysOf(12));
    photos.paused = true;
    signedIn({
      ...bucketList('photos'),
      ...photos.routes,
      ...passwordCheck(),
      'GET /users': () => json(200, []),
    });
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(summary()).toBe('Deleting 0 of 12 from photos');
    });

    window.location.hash = '#/users';
    await screen.findByRole('heading', { name: 'Users', level: 1 });
    expect(summary()).toBe('Deleting 0 of 12 from photos');

    photos.paused = false;
    await waitFor(
      () => {
        expect(noticeTitles()).toContain('Done: Deleted every object of photos: 12 objects');
      },
      { timeout: 4000 },
    );
    expect(photos.held.size).toBe(0);
    const notices = openNotices();
    expect(notices.getByRole('link', { name: 'Open photos' }).getAttribute('href')).toBe('#/buckets/photos');
  });

  it('does not hold the page: the server goes on when it is left', async () => {
    const add = vi.spyOn(window, 'addEventListener');
    const photos = fakeBucket('photos', keysOf(3));
    photos.paused = true;
    signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(photos.started).toHaveLength(1);
    });
    await settle(50);
    expect(add.mock.calls.filter(([type]) => type === 'beforeunload')).toHaveLength(0);
  });

  it('goes on while the session is locked, and says how it ended once it is asked again', async () => {
    const photos = fakeBucket('photos', keysOf(20));
    photos.paused = true;
    let locked = false;
    const api = signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    const answer = photos.routes['GET /activities/*'] as Handler;
    api.on({ 'GET /activities/*': (call) => (locked ? refusal(423, 'SessionLocked', 'The session is locked') : answer(call)) });
    await openBucketQuickly();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(photos.started).toHaveLength(1);
    });
    locked = true;
    await settle(50);
    // Asked about and refused: nothing is stopped, nothing is said yet.
    expect(api.callsTo('POST', '/activities/activity-1/cancel')).toHaveLength(0);
    expect(summary()).toBe('Deleting 0 of 20 from photos');
    locked = false;
    photos.paused = false;
    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted every object of photos: 20 objects');
    });
  });

  it('says why when the server could not walk the whole bucket', async () => {
    const photos = fakeBucket('photos', keysOf(8));
    photos.listingFails = 5;
    signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(noticeTitles()).toContain('Not done: Deleted 5 objects from photos, and stopped');
    });
    expect(openNotices().getByText(/The bucket could not be listed: the store was unavailable\./)).toBeDefined();
    expect(photos.held.size).toBe(3);
  });

  it('says that the server lost it when the node that ran it is gone', async () => {
    const photos = fakeBucket('photos', keysOf(4));
    photos.paused = true;
    const api = signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucketQuickly();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(photos.started).toHaveLength(1);
    });
    api.on({ 'GET /activities/*': () => problem(404, 'No such entity') });
    await waitFor(() => {
      expect(noticeTitles().some((title) => title.includes('from photos') && title.includes('stopped'))).toBe(true);
    });
    expect(openNotices().getByText(/The node that ran it restarted or left/)).toBeDefined();
  });
});

describe('"Delete selected"', () => {
  it('starts one deletion on the server with the ticked keys, beside "Delete all" of another bucket', async () => {
    const photos = fakeBucket('photos', keysOf(20));
    photos.paused = true;
    const docs = fakeBucket('docs', keysOf(6, 100));
    signedIn({ ...bucketList('photos', 'docs'), ...photos.routes, ...docs.routes, ...passwordCheck() });
    await openBucket('photos');
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(photos.started).toHaveLength(1);
    });

    window.location.hash = '#/buckets/docs';
    await screen.findByRole('heading', { name: 'docs', level: 1 });
    fireEvent.click(await screen.findByLabelText('Select all on this page'));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));
    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted 6 objects from docs');
    });
    expect(docs.started).toEqual([{ keys: keysOf(6, 100) }]);
    expect(docs.held.size).toBe(0);
    expect(summary()).toBe('Deleting 0 of 20 from photos');

    photos.paused = false;
    await waitFor(
      () => {
        expect(noticeTitles()).toContain('Done: Deleted every object of photos: 20 objects');
      },
      { timeout: 4000 },
    );
  });

  it('asks for no password, and deletes what was ticked and nothing else', async () => {
    const photos = fakeBucket('photos', keysOf(15));
    const api = signedIn({ ...bucketList('photos'), ...photos.routes });
    await openBucket();
    fireEvent.click(await screen.findByLabelText('Select k0002'));
    fireEvent.click(await screen.findByLabelText('Select k0005'));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));
    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted 2 objects from photos');
    });
    expect(photos.started).toEqual([{ keys: ['k0002', 'k0005'] }]);
    expect(photos.held.size).toBe(13);
    expect(api.callsTo('POST', '/session/unlock')).toHaveLength(0);
  });
});

describe('deleting, and what else goes on', () => {
  it('starts again, with the new tokens, a deletion answered 401 because the password replaced its tokens', async () => {
    const photos = fakeBucket('photos', keysOf(4));
    const docs = fakeBucket('docs', keysOf(5, 100));
    const session = tokens();
    let hold: Promise<void> | undefined;
    let letGo: () => void = () => undefined;
    const api = signedIn({
      ...bucketList('photos', 'docs'),
      ...photos.routes,
      ...docs.routes,
      ...passwordCheck(undefined, session.accepted),
    });
    const startDocs = session.guard(docs.routes['POST /buckets/docs/deletions'] as Handler);
    // The start of the deletion of docs is held on its way, with the tokens of before.
    const inner = globalThis.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (hold === undefined && new URL(request.url).pathname.endsWith('/buckets/docs/deletions')) {
        hold = new Promise<void>((resolve) => {
          letGo = resolve;
        });
        await hold;
      }
      return inner(request);
    });
    api.on({ 'POST /buckets/docs/deletions': startDocs });
    await openBucket('docs');
    fireEvent.click(await screen.findByLabelText('Select all on this page'));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));
    await waitFor(() => {
      expect(hold).toBeDefined();
    });

    // The password replaces the tokens while the start is on its way.
    window.location.hash = '#/buckets/photos';
    await screen.findByRole('heading', { name: 'photos', level: 1 });
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(api.callsTo('POST', '/session/unlock')).toHaveLength(1);
    });
    await settle(50);
    letGo();

    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted 5 objects from docs');
    });
    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted every object of photos: 4 objects');
    });
    // Still signed in, and the start was sent once more, with the new token.
    expect(screen.queryByRole('heading', { name: 'Sign in', level: 1 })).toBeNull();
    const sent = api.callsTo('POST', '/buckets/docs/deletions');
    expect(sent.map((call) => call.headers.get('X-CSRF-Token'))).toEqual([CSRF_TOKEN, NEW_CSRF]);
    expect(docs.started).toHaveLength(1);
  });

  it('does the same when the 401 comes before the console has heard that the password was accepted', async () => {
    const photos = fakeBucket('photos', keysOf(2));
    const docs = fakeBucket('docs', keysOf(5, 100));
    const session = tokens();
    let hold: Promise<void> | undefined;
    let letGo: () => void = () => undefined;
    const api = signedIn({
      ...bucketList('photos', 'docs'),
      ...photos.routes,
      ...docs.routes,
      ...passwordCheck(undefined, session.accepted),
    });
    api.on({ 'POST /buckets/docs/deletions': session.guard(docs.routes['POST /buckets/docs/deletions'] as Handler) });
    // The first start of the deletion of docs is held before it reaches the server.
    const inner = globalThis.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (hold === undefined && new URL(request.url).pathname.endsWith('/buckets/docs/deletions')) {
        hold = new Promise<void>((resolve) => {
          letGo = resolve;
        });
        await hold;
      }
      return inner(request);
    });
    const check = holdPasswordAnswer();
    await openBucket('docs');
    fireEvent.click(await screen.findByLabelText('Select all on this page'));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));
    await waitFor(() => {
      expect(hold).toBeDefined();
    });
    window.location.hash = '#/buckets/photos';
    await screen.findByRole('heading', { name: 'photos', level: 1 });
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(check.reached()).toBe(true);
    });

    // The server has new tokens; the console not yet. The start is answered 401 now.
    letGo();
    await settle(50);
    expect(screen.queryByRole('heading', { name: 'Sign in', level: 1 })).toBeNull();
    check.release();

    await waitFor(() => {
      expect(noticeTitles()).toContain('Done: Deleted 5 objects from docs');
    });
    expect(docs.held.size).toBe(0);
    expect(docs.started).toHaveLength(1);
    expect(api.callsTo('POST', '/buckets/docs/deletions').map((call) => call.headers.get('X-CSRF-Token'))).toEqual([
      CSRF_TOKEN,
      NEW_CSRF,
    ]);
    expect(screen.queryByRole('heading', { name: 'Sign in', level: 1 })).toBeNull();
  });

  it('deletes nothing when the screen is left while the password is being checked', async () => {
    const photos = fakeBucket('photos', keysOf(5));
    const api = signedIn({
      ...bucketList('photos'),
      ...photos.routes,
      ...passwordCheck(),
      'GET /users': () => json(200, []),
    });
    const check = holdPasswordAnswer();
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(check.reached()).toBe(true);
    });
    // Nothing else is deleted from here while it is checked.
    expect((screen.getByRole('button', { name: 'Delete selected' }) as HTMLButtonElement).disabled).toBe(true);

    window.location.hash = '#/users';
    await screen.findByRole('heading', { name: 'Users', level: 1 });
    check.release();
    await settle(100);
    expect(api.callsTo('POST', '/buckets/photos/deletions')).toHaveLength(0);
    expect(photos.held.size).toBe(5);
    expect(summary()).toBe('No uploads in progress');
  });

  it('signs out at once while objects are being deleted: they go on on the server', async () => {
    const photos = fakeBucket('photos', keysOf(10));
    photos.paused = true;
    const api = signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck(), 'DELETE /session': () => noContent() });
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(photos.started).toHaveLength(1);
    });

    fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
    await waitFor(() => {
      expect(api.callsTo('DELETE', '/session')).toHaveLength(1);
    });
    expect(await screen.findByRole('heading', { name: 'Sign in', level: 1 })).toBeDefined();
    // Nothing asked the server to stop it.
    expect(api.callsTo('POST', '/activities/activity-1/cancel')).toHaveLength(0);
  });

  it("follows the user's own deletion that runs on the server when the console opens again", async () => {
    const photos = fakeBucket('photos', keysOf(6));
    photos.paused = true;
    const api = signedIn({ ...bucketList('photos'), ...photos.routes, ...passwordCheck() });
    await openBucket();
    await askDeleteAll();
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(photos.started).toHaveLength(1);
    });
    // The page is loaded again: a new console, which knows of no deletion.
    cleanup();
    render(<App />);
    await screen.findByRole('heading', { name: 'photos', level: 1 });
    await waitFor(() => {
      expect(summary()).toBe('Deleting 0 of at least 0 from photos');
    });
    expect(api.callsTo('GET', '/activities').length).toBeGreaterThan(0);
    photos.paused = false;
    await waitFor(
      () => {
        expect(noticeTitles()).toContain('Done: Deleted every object of photos: 6 objects');
      },
      { timeout: 4000 },
    );
    // It was started once.
    expect(photos.started).toHaveLength(1);
  });

  it('begins nothing when a deletion of the bucket began while the password was checked, and says why', async () => {
    fakeApiForDialog();
    const check = holdPasswordAnswer();
    const confirmed = vi.fn();
    const usage = { data: undefined, error: null, loading: true, reload: () => undefined };
    const { rerender } = render(
      <DeletionsProvider>
        <DeleteAll bucket="photos" usage={usage} disabled={false} onConfirmed={confirmed} />
      </DeletionsProvider>,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Delete all' }));
    deleteAllWith(PASSWORD);
    await waitFor(() => {
      expect(check.reached()).toBe(true);
    });
    rerender(
      <DeletionsProvider>
        <DeleteAll bucket="photos" usage={usage} disabled onConfirmed={confirmed} />
      </DeletionsProvider>,
    );
    check.release();
    expect((await screen.findByRole('alert')).textContent).toBe(BEGAN_MEANWHILE);
    expect(confirmed).not.toHaveBeenCalled();
  });
});

/** The fake API the dialog by itself needs: the check of the password. */
function fakeApiForDialog() {
  return signedIn(passwordCheck());
}
