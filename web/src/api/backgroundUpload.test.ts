import { afterEach, describe, expect, it, vi } from 'vitest';

import { fakeApi, json } from '../test/fakeApi';
import { createUploads } from '../uploads/engine';
import {
  ApiError,
  backgroundFetchStall,
  FILE_NOT_READABLE,
  READ_WHOLE_IN_MEMORY,
  UPLOAD_CUT_SHORT,
  UPLOAD_NOT_WHOLE,
  uploadObjectWithProgress,
  uploadsCarried,
} from './client';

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

  /** Whether the browser still holds the answer for the page to match. */
  kept = true;

  match = () => Promise.resolve(this.kept ? { responseReady: Promise.resolve(this.response) } : undefined);

  /**
   * Moves the upload on: bytes sent, and how it ended when it has. 'success'
   * is "the browser sent it and the server answered": as in Chromium (and
   * the specification), an answer that is not 2xx ends it as a failure of
   * reason 'bad-status', its answer still to be matched.
   */
  step(uploaded: number, result: '' | 'success' | 'failure' = '') {
    this.uploaded = uploaded;
    this.result = result;
    if (result === 'success' && !this.response.ok) {
      this.result = 'failure';
      this.failureReason = 'bad-status';
    }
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
    // How large the file is: the API refuses a body that is not (PLAN Goal BK).
    expect(sent?.request.headers.get('X-CactusFS-Content-Length')).toBe('5');
    // The path of the file, as far as the browser gives it (ADR-0054).
    expect(sent?.request.headers.get('X-CactusFS-Original-Path')).toBe('hello.txt');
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
    // As a browser ends it: a failure of a bad status, whose answer is read.
    expect(registration.failureReason).toBe('bad-status');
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
    const api = fakeApi();
    offerBackgroundFetch();
    registration.response = new Response('<html>413 Request Entity Too Large</html>', { status: 413 });
    const done = uploadObjectWithProgress('b', 'k', new File(['x'], 'x.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(1, 'success');
    const error: unknown = await done.catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.status === 413).toBe(true);
    // Final: the whole file is not sent again from the page (PLAN AM.7, BK.4).
    expect(api.xhrs).toHaveLength(0);
    expect(backgroundFetchStall.seen).toBe(false);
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
    await expect(uploadObjectWithProgress('b', 'k2', new File(['12345'], 'x.txt'), () => undefined)).resolves.toEqual(METADATA);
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

// Chrome on macOS sent the PUT without its body (2026-12-23): the objects
// were stored empty, and the console called them stored (PLAN Goal BK).
describe('an upload that does not arrive whole', () => {
  const incomplete = (body: number, file: number) =>
    new Response(
      JSON.stringify({
        type: 'about:blank',
        title: 'The upload did not arrive whole',
        status: 400,
        code: 'IncompleteBody',
        detail: `the body is ${String(body)} bytes; the file is ${String(file)}`,
      }),
      { status: 400, headers: { 'Content-Type': 'application/problem+json' } },
    );

  it('is refused when Background Fetch sends no body, and is sent from the page with the same key, whole', async () => {
    const api = fakeApi({
      'PUT /buckets/b/object': (call) =>
        call.headers.get('X-CactusFS-Content-Length') === String(call.body.length)
          ? json(200, { ...METADATA, size: call.body.length })
          : incomplete(call.body.length, Number(call.headers.get('X-CactusFS-Content-Length'))),
    });
    offerBackgroundFetch();
    // The browser "sent" it: every byte counted, no body on the wire.
    registration.response = incomplete(0, 5);
    const rekeyed: string[] = [];
    const done = uploadObjectWithProgress(
      'b',
      'k',
      new File(['hello'], 'hello.txt'),
      () => undefined,
      'key-bk',
      undefined,
      undefined,
      (key) => rekeyed.push(key),
    );
    await until(() => requests.length === 1);
    expect(requests[0]?.request.headers.get('X-CactusFS-Content-Length')).toBe('5');
    registration.step(5, 'success');
    await expect(done).resolves.toEqual({ ...METADATA, size: 5 });
    // The browser ended it as a failure of a bad status; its answer was read.
    expect(registration.result).toBe('failure');
    expect(registration.failureReason).toBe('bad-status');
    // Sent from the page, under the same key: the refusal was not kept.
    expect(api.xhrs).toHaveLength(1);
    const puts = api.callsTo('PUT', '/buckets/b/object');
    expect(puts.map((call) => call.headers.get('Idempotency-Key'))).toEqual(['key-bk']);
    expect(puts.map((call) => call.headers.get('X-CactusFS-Content-Length'))).toEqual(['5']);
    expect(puts.map((call) => call.body)).toEqual(['hello']);
    expect(rekeyed).toEqual([]);
    expect(backgroundFetchStall.seen).toBe(true);
    expect(uploadsCarried()).toBe(0);
    // Later uploads of this page are sent from it at once.
    await expect(uploadObjectWithProgress('b', 'k2', new File(['world'], 'w.txt'), () => undefined)).resolves.toEqual({
      ...METADATA,
      size: 5,
    });
    expect(requests).toHaveLength(1);
    expect(api.xhrs).toHaveLength(2);
  });

  it('is sent from the page under the same key when the browser drops the body of a refusal (2026-12-24)', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': (call) => json(200, { ...METADATA, size: call.body.length }) });
    offerBackgroundFetch();
    // Chrome kept the status of the API's refusal and nothing of its body.
    registration.response = new Response('', { status: 400 });
    const rekeyed: string[] = [];
    const done = uploadObjectWithProgress(
      'b',
      'k',
      new File(['hello'], 'hello.txt'),
      () => undefined,
      'key-bare',
      undefined,
      undefined,
      (key) => rekeyed.push(key),
    );
    await until(() => requests.length === 1);
    registration.step(5, 'success');
    // Not "The server answered 400": the page heard the API for itself.
    await expect(done).resolves.toEqual({ ...METADATA, size: 5 });
    expect(registration.failureReason).toBe('bad-status');
    const puts = api.callsTo('PUT', '/buckets/b/object');
    expect(puts.map((call) => call.headers.get('Idempotency-Key'))).toEqual(['key-bare']);
    expect(puts.map((call) => call.body)).toEqual(['hello']);
    expect(rekeyed).toEqual([]);
    expect(backgroundFetchStall.seen).toBe(true);
    expect(uploadsCarried()).toBe(0);
  });

  it('is sent from the page under the same key after a bare 5xx, and stored once', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': (call) => json(200, { ...METADATA, size: call.body.length }) });
    offerBackgroundFetch();
    registration.response = new Response('<html>502 Bad Gateway</html>', { status: 502 });
    const done = uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), () => undefined, 'key-502');
    await until(() => requests.length === 1);
    registration.step(5, 'success');
    await expect(done).resolves.toEqual({ ...METADATA, size: 5 });
    const puts = api.callsTo('PUT', '/buckets/b/object');
    expect(puts.map((call) => call.headers.get('Idempotency-Key'))).toEqual(['key-502']);
  });

  it('is not sent again after a bare 401: the session is over, and is told so once', async () => {
    const api = fakeApi();
    offerBackgroundFetch();
    registration.response = new Response('', { status: 401 });
    const done = uploadObjectWithProgress('b', 'k', new File(['x'], 'x.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(1, 'success');
    const error: unknown = await done.catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.status === 401).toBe(true);
    expect(api.xhrs).toHaveLength(0);
    expect(backgroundFetchStall.seen).toBe(false);
  });

  it('is sent from the page under a new key when a node stored another size than the file', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': (call) => json(200, { ...METADATA, size: call.body.length }) });
    offerBackgroundFetch();
    // A node of a release before the refusal stored what it got: nothing.
    registration.response = json(200, { ...METADATA, size: 0 });
    const rekeyed: string[] = [];
    const done = uploadObjectWithProgress(
      'b',
      'k',
      new File(['hello'], 'hello.txt'),
      () => undefined,
      'key-old',
      undefined,
      undefined,
      (key) => rekeyed.push(key),
    );
    await until(() => requests.length === 1);
    registration.step(5, 'success');
    await expect(done).resolves.toEqual({ ...METADATA, size: 5 });
    // The old key holds the answer of the empty object; the whole file is a
    // new upload, and whoever keeps the key is told.
    const keys = api.callsTo('PUT', '/buckets/b/object').map((call) => call.headers.get('Idempotency-Key'));
    expect(keys).toHaveLength(1);
    expect(keys[0]).not.toBe('key-old');
    expect(rekeyed).toEqual(keys);
    expect(backgroundFetchStall.seen).toBe(true);
  });

  it('is a failure in words when the page is answered with another size than the file', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, { ...METADATA, size: 0 }) });
    const progress: number[] = [];
    const error: unknown = await uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), (sent) =>
      progress.push(sent),
    ).catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(ApiError);
    expect((error as ApiError).problem).toMatchObject({
      code: UPLOAD_NOT_WHOLE,
      title: 'Stored 0 bytes of 5: the upload was not whole',
    });
    // Never said to be all sent.
    expect(progress).not.toContain(5);
    expect(api.callsTo('PUT', '/buckets/b/object')[0]?.headers.get('X-CactusFS-Content-Length')).toBe('5');
  });

  it('is shown failed by the uploads, and sent again as a new upload', async () => {
    let size = 0;
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, { ...METADATA, size }) });
    const notices: unknown[] = [];
    const engine = createUploads((notice) => {
      notices.push(notice);
    });
    engine.start('b', [{ file: new File(['hello'], 'hello.txt'), key: 'k' }]);
    await until(() => notices.length === 1);
    expect(engine.getState().uploads[0]).toMatchObject({
      state: 'failed',
      reason: 'Stored 0 bytes of 5: the upload was not whole',
    });
    // Not tried again by itself: the answer is no failure of the connection.
    expect(api.xhrs).toHaveLength(1);
    size = 5;
    engine.retryFailed();
    await until(() => engine.getState().uploads[0]?.state === 'stored');
    expect(engine.getState().uploads[0]?.state).toBe('stored');
    const keys = api.callsTo('PUT', '/buckets/b/object').map((call) => call.headers.get('Idempotency-Key'));
    expect(keys).toHaveLength(2);
    expect(keys[1]).not.toBe(keys[0]);
    engine.dispose();
  });

  it('is stored by the uploads from the page when Background Fetch sends no body', async () => {
    const api = fakeApi({
      'PUT /buckets/b/object': (call) =>
        call.body.length === 5 ? json(200, { ...METADATA, size: 5 }) : incomplete(call.body.length, 5),
    });
    offerBackgroundFetch();
    registration.response = incomplete(0, 5);
    const engine = createUploads(() => undefined);
    engine.start('b', [{ file: new File(['hello'], 'hello.txt'), key: 'k' }]);
    await until(() => requests.length === 1);
    registration.step(5, 'success');
    await until(() => engine.getState().uploads[0]?.state === 'stored');
    expect(engine.getState().uploads[0]?.state).toBe('stored');
    expect(api.xhrs).toHaveLength(1);
    engine.dispose();
  });

  it('is sent from the page with the same key when the browser ends it with a bad status and keeps no answer', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': (call) => json(200, { ...METADATA, size: call.body.length }) });
    offerBackgroundFetch();
    registration.response = incomplete(0, 5);
    registration.kept = false;
    const done = uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), () => undefined, 'key-lost');
    await until(() => requests.length === 1);
    registration.step(5, 'success');
    await expect(done).resolves.toEqual({ ...METADATA, size: 5 });
    expect(api.callsTo('PUT', '/buckets/b/object').map((call) => call.headers.get('Idempotency-Key'))).toEqual(['key-lost']);
    expect(backgroundFetchStall.seen).toBe(true);
  });

  it('is a failure, not sent again, when a 2xx answer says no size', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    registration.response = json(200, { key: 'k' });
    const done = uploadObjectWithProgress('b', 'k', new File(['hello'], 'hello.txt'), () => undefined);
    await until(() => requests.length === 1);
    registration.step(5, 'success');
    const error: unknown = await done.catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.code === 'UnexpectedResponse').toBe(true);
    // Not sent again under a new key: it may have been stored.
    expect(api.xhrs).toHaveLength(0);
    expect(backgroundFetchStall.seen).toBe(false);
  });
});

describe('a file read whole before it is sent (PLAN BK.5)', () => {
  it('is not sent when the browser cannot read it, and says so in words', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    const file = new File(['hello'], 'CD293974.webp', { type: 'image/webp' });
    Object.defineProperty(file, 'arrayBuffer', { value: () => Promise.reject(new DOMException('gone', 'NotReadableError')) });
    const error: unknown = await uploadObjectWithProgress('b', 'k', file, () => undefined).catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.code === FILE_NOT_READABLE).toBe(true);
    expect(error instanceof ApiError && error.problem.title).toContain('CD293974.webp');
    expect(error instanceof ApiError && error.problem.title).toContain('Choose it again');
    // Nothing went to the browser or the API.
    expect(requests).toHaveLength(0);
    expect(api.xhrs).toHaveLength(0);
  });

  it('is not sent when the browser reads fewer bytes than the file has', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    const file = new File(['hello'], 'short.webp');
    Object.defineProperty(file, 'arrayBuffer', { value: () => Promise.resolve(new ArrayBuffer(2)) });
    const error: unknown = await uploadObjectWithProgress('b', 'k', file, () => undefined).catch((caught: unknown) => caught);
    expect(error instanceof ApiError && error.problem.code === FILE_NOT_READABLE).toBe(true);
    expect(api.xhrs).toHaveLength(0);
  });

  it('sends the bytes it read, with the path the file came from', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': (call) => json(200, { ...METADATA, size: call.body.length }) });
    const file = new File(['hello'], 'beach.jpg', { type: 'image/jpeg' });
    Object.defineProperty(file, 'webkitRelativePath', { value: 'Holiday/beach.jpg' });
    await expect(uploadObjectWithProgress('b', 'k', file, () => undefined)).resolves.toEqual({ ...METADATA, size: 5 });
    const [put] = api.callsTo('PUT', '/buckets/b/object');
    expect(put?.body).toBe('hello');
    expect(put?.headers.get('X-CactusFS-Original-Path')).toBe(encodeURIComponent('Holiday/beach.jpg'));
    expect(put?.headers.get('Content-Type')).toBe('image/jpeg');
  });

  it('keeps the path the file came from when Background Fetch carries the copy', async () => {
    fakeApi({ 'PUT /buckets/b/object': () => json(200, METADATA) });
    offerBackgroundFetch();
    const file = new File(['hello'], 'beach.jpg', { type: 'image/jpeg' });
    Object.defineProperty(file, 'webkitRelativePath', { value: 'Holiday/beach.jpg' });
    void uploadObjectWithProgress('b', 'k', file, () => undefined).catch(() => undefined);
    await until(() => requests.length === 1);
    expect(requests[0]?.request.headers.get('X-CactusFS-Original-Path')).toBe(encodeURIComponent('Holiday/beach.jpg'));
  });

  it('sends a file larger than it copies into memory as it is, from the disk', async () => {
    const api = fakeApi({ 'PUT /buckets/b/object': (call) => json(200, { ...METADATA, size: call.body.length }) });
    const file = new File(['hello'], 'big.bin');
    Object.defineProperty(file, 'size', { value: READ_WHOLE_IN_MEMORY + 1 });
    let read = false;
    Object.defineProperty(file, 'arrayBuffer', {
      value: () => {
        read = true;
        return Promise.resolve(new ArrayBuffer(0));
      },
    });
    void uploadObjectWithProgress('b', 'k', file, () => undefined).catch(() => undefined);
    await vi.waitFor(() => {
      expect(api.xhrs).toHaveLength(1);
    });
    expect(read).toBe(false);
  });

  it('names a proxy when it refuses a body shorter than it said, not the server', async () => {
    fakeApi({
      'PUT /buckets/b/object': () =>
        new Response('<html><head><title>400 Bad Request</title></head><body><center>a proxy</center></body></html>', {
          status: 400,
          headers: { 'Content-Type': 'text/html' },
        }),
    });
    const error: unknown = await uploadObjectWithProgress('b', 'k', new File(['hello'], 'CD293974.webp'), () => undefined).catch(
      (caught: unknown) => caught,
    );
    expect(error instanceof ApiError && error.problem.code === UPLOAD_CUT_SHORT).toBe(true);
    expect(error instanceof ApiError && error.problem.title).toContain('A proxy in front of CactusFS refused CD293974.webp');
  });
});
