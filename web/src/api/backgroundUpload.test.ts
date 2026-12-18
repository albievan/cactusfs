import { afterEach, describe, expect, it } from 'vitest';

import { fakeApi, json } from '../test/fakeApi';
import { createUploads } from '../uploads/engine';
import { ApiError, backgroundFetchStall, uploadObjectWithProgress, uploadsCarried } from './client';

// Uploads carried by the browser's Background Fetch (PLAN Goal AG): they go
// on after the tab is closed. jsdom has none: a fake stands for it.

const METADATA = {
  bucket: 'b',
  key: 'k',
  size: 5,
  etag: '"e"',
  last_modified: '2026-12-14T00:00:00Z',
  content_type: 'text/plain',
  encryption: 'SSE-S3',
};

class FakeRegistration extends EventTarget {
  uploaded = 0;
  uploadTotal = 0;
  result: '' | 'success' | 'failure' = '';
  failureReason = '';
  aborted = false;
  response = json(200, METADATA);

  abort = () => {
    this.aborted = true;
    this.result = 'failure';
    this.failureReason = 'aborted';
    this.dispatchEvent(new Event('progress'));
    return Promise.resolve(true);
  };

  match = () => Promise.resolve({ responseReady: Promise.resolve(this.response) });

  /** Moves the upload on: bytes sent, and how it ended when it has. */
  step(uploaded: number, result: '' | 'success' | 'failure' = '') {
    this.uploaded = uploaded;
    this.result = result;
    this.dispatchEvent(new Event('progress'));
  }
}

let requests: { id: string; request: Request; options: { title: string; uploadTotal: number } }[] = [];
let registration = new FakeRegistration();
let refuse = false;

function offerBackgroundFetch() {
  requests = [];
  registration = new FakeRegistration();
  refuse = false;
  const backgroundFetch = {
    fetch: (id: string, list: Request[], options: { title: string; uploadTotal: number }) => {
      if (refuse) {
        return Promise.reject(new TypeError('requests with a body are not supported'));
      }
      requests.push({ id, request: list[0] as Request, options });
      registration.uploadTotal = options.uploadTotal;
      return Promise.resolve(registration);
    },
  };
  Object.defineProperty(navigator, 'serviceWorker', {
    configurable: true,
    value: { getRegistration: () => Promise.resolve({ active: {}, backgroundFetch }) },
  });
}

afterEach(() => {
  Reflect.deleteProperty(navigator, 'serviceWorker');
  Object.assign(backgroundFetchStall, { firstByteMs: 10_000, stallMs: 60_000, seen: false });
});

async function until(what: () => boolean) {
  for (let i = 0; i < 500 && !what(); i += 1) {
    await new Promise((resolve) => {
      setTimeout(resolve, 1);
    });
  }
}

describe('an upload carried by Background Fetch', () => {
  it('is handed to the browser with what the API needs, says how far it is, and takes its answer', async () => {
    fakeApi();
    offerBackgroundFetch();
    const seen: number[] = [];
    const file = new File(['hello'], 'hello.txt', { type: 'text/plain' });
    const done = uploadObjectWithProgress('b', 'k', file, (sent) => seen.push(sent), 'key-1', undefined, 'team=a');
    await until(() => requests.length === 1);
    const [sent] = requests;
    expect(sent?.request.method).toBe('PUT');
    expect(new URL(sent?.request.url ?? '').pathname + new URL(sent?.request.url ?? '').search).toBe('/api/v1/buckets/b/object?key=k');
    expect(sent?.request.headers.get('Idempotency-Key')).toBe('key-1');
    expect(sent?.request.headers.get('Content-Type')).toBe('text/plain');
    expect(sent?.request.headers.get('X-CactusFS-Tagging')).toBe('team=a');
    expect(sent?.options.uploadTotal).toBe(5);
    expect(sent?.options.title).toBe('Uploading hello.txt to CactusFS');
    // Carried by the browser: nothing is lost if the tab is closed.
    expect(uploadsCarried()).toBe(1);
    registration.step(2);
    registration.step(5, 'success');
    await expect(done).resolves.toEqual(METADATA);
    expect(seen).toEqual([2, 5, 5]);
    expect(uploadsCarried()).toBe(0);
  });

  it('is refused as the API refuses it', async () => {
    fakeApi();
    offerBackgroundFetch();
    registration.response = json(403, { type: 'about:blank', title: 'Access denied', status: 403, code: 'AccessDenied' });
    const done = uploadObjectWithProgress('b', 'k', new File(['x'], 'x.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(1, 'success');
    const error: unknown = await done.catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.code === 'AccessDenied').toBe(true);
  });

  it('is refused as too large (413) as the API refuses it, and is not sent from the page instead (PLAN AM.7)', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    registration.response = new Response(
      JSON.stringify({ type: 'about:blank', title: 'Request body too large', status: 413, code: 'EntityTooLarge', detail: '8388608' }),
      { status: 413, headers: { 'Content-Type': 'application/problem+json' } },
    );
    const done = uploadObjectWithProgress('b', 'k', new File(['x'], 'x.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(1, 'success');
    const error: unknown = await done.catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.status === 413 && error.problem.detail === '8388608').toBe(true);
    expect(api.xhrs).toHaveLength(0);
    expect(backgroundFetchStall.seen).toBe(false);
    expect(uploadsCarried()).toBe(0);
  });

  it('is a 413 too when the answer is not problem+json', async () => {
    fakeApi();
    offerBackgroundFetch();
    registration.response = new Response('<html>413 Request Entity Too Large</html>', { status: 413 });
    const done = uploadObjectWithProgress('b', 'k', new File(['x'], 'x.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(1, 'success');
    const error: unknown = await done.catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.status === 413).toBe(true);
  });

  it('is said by the uploads to be larger than the limit, once, and not tried again (PLAN AM.7)', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    registration.response = new Response(
      JSON.stringify({ type: 'about:blank', title: 'Request body too large', status: 413, code: 'EntityTooLarge', detail: '1048576' }),
      { status: 413, headers: { 'Content-Type': 'application/problem+json' } },
    );
    const notices: unknown[] = [];
    const engine = createUploads((notice) => {
      notices.push(notice);
    });
    engine.start('b', [{ file: new File(['x'], 'x.txt'), key: 'k' }]);
    await until(() => requests.length === 1);
    registration.step(1, 'success');
    await until(() => notices.length === 1);
    expect(engine.getState().uploads[0]).toMatchObject({
      state: 'failed',
      reason: 'Not stored: the file is larger than your upload limit of 1 MiB.',
    });
    expect(requests).toHaveLength(1);
    expect(api.xhrs).toHaveLength(0);
    engine.dispose();
  });

  it('is sent from the page where the browser will not carry it', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    refuse = true;
    await expect(uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), () => undefined)).resolves.toEqual(METADATA);
    expect(api.xhrs).toHaveLength(1);
    // Sent from the page: never counted as carried.
    expect(uploadsCarried()).toBe(0);
  });

  it('is stopped in the browser when it is cancelled', async () => {
    fakeApi();
    offerBackgroundFetch();
    const stop = new AbortController();
    const done = uploadObjectWithProgress('b', 'k', new File(['x'], 'x.txt'), () => undefined, 'key-2', stop.signal);
    await until(() => requests.length === 1);
    stop.abort();
    const error: unknown = await done.catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.title === 'The upload was stopped').toBe(true);
    expect(registration.aborted).toBe(true);
  });

  // Chrome on macOS took the request and never sent a byte (2026-12-17): the
  // upload sat at 0 % with no failure. The page sends it instead.
  it('is sent from the page when the browser takes it and sends nothing', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    Object.assign(backgroundFetchStall, { firstByteMs: 20, stallMs: 1_000 });
    const done = uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), () => undefined, 'key-3');
    await until(() => requests.length === 1);
    await expect(done).resolves.toEqual(METADATA);
    expect(registration.aborted).toBe(true);
    expect(api.xhrs).toHaveLength(1);
    // The same key: an upload the browser did deliver is not stored twice.
    expect(api.callsTo('PUT', '/buckets/b/object').map((call) => call.headers.get('Idempotency-Key'))).toEqual(['key-3']);
    expect(uploadsCarried()).toBe(0);
    // Later uploads of this page are sent from it at once.
    await expect(uploadObjectWithProgress('b', 'k2', new File(['x'], 'x.txt'), () => undefined)).resolves.toEqual(METADATA);
    expect(requests).toHaveLength(1);
    expect(api.xhrs).toHaveLength(2);
  });

  it('is sent from the page when it stops part of the way', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    Object.assign(backgroundFetchStall, { firstByteMs: 1_000, stallMs: 30 });
    const done = uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(2);
    await expect(done).resolves.toEqual(METADATA);
    expect(registration.aborted).toBe(true);
    expect(api.xhrs).toHaveLength(1);
  });

  it('waits for the answer however long it takes once every byte is sent', async () => {
    const api = fakeApi();
    offerBackgroundFetch();
    Object.assign(backgroundFetchStall, { firstByteMs: 10, stallMs: 10 });
    const done = uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(5);
    await new Promise((resolve) => {
      setTimeout(resolve, 60);
    });
    expect(registration.aborted).toBe(false);
    registration.step(5, 'success');
    await expect(done).resolves.toEqual(METADATA);
    expect(api.xhrs).toHaveLength(0);
    expect(backgroundFetchStall.seen).toBe(false);
  });
});
