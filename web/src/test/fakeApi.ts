import { vi } from 'vitest';

/** One request the console made, as the fake API saw it. */
export interface Call {
  /** The HTTP method. */
  method: string;
  /** The path below /api/v1, for example `/buckets/photos/objects`. */
  path: string;
  /** The query of the address. */
  query: URLSearchParams;
  /** The request headers. */
  headers: Headers;
  /** The request body as text; empty when there was none. */
  body: string;
  /** What the request asked for credentials (`same-origin`, …). */
  credentials: RequestCredentials;
  /** The signal of the request: aborted when the console gave the request up. */
  signal: AbortSignal;
}

/**
 * Answers one request; the key it is registered under is `METHOD /path`, or
 * `METHOD /prefix*` for every path that begins with the prefix.
 */
export type Handler = (call: Call) => Response;

/** The fake API: what it was asked, and a way to change its answers. */
export interface FakeApi {
  /** Every request so far, oldest first. */
  calls: Call[];
  /** The requests made with this method to this path. */
  callsTo: (method: string, path: string) => Call[];
  /** Adds or replaces answers. */
  on: (routes: Record<string, Handler>) => void;
  /** Every upload made with XMLHttpRequest so far, oldest first. */
  xhrs: FakeXHR[];
}

/** A JSON answer. */
export function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

/** An answer without a body. */
export function noContent(): Response {
  return new Response(null, { status: 204 });
}

/** A refusal, as application/problem+json. */
export function problem(status: number, title: string, detail?: string, requestId?: string): Response {
  const body = { type: 'about:blank', title, status, code: 'Test', detail, request_id: requestId };
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/problem+json' },
  });
}

/**
 * What the API answers to an Idempotency-Key whose first request has not
 * finished: 409 with the code `RequestInProgress`, as adminapi/handler.go
 * has it.
 */
export function inProgress(): Response {
  const body = { type: 'about:blank', title: 'Request in progress', status: 409, code: 'RequestInProgress' };
  return new Response(JSON.stringify(body), {
    status: 409,
    headers: { 'Content-Type': 'application/problem+json' },
  });
}

/**
 * The same answer as the API gives it again to the Idempotency-Key it kept
 * it under: with the header that says so.
 */
export function replayed(answer: Response): Response {
  answer.headers.set('Idempotent-Replayed', 'true');
  return answer;
}

/**
 * A refusal with the code the API gives it, for what the console tells by
 * the code, and with whatever headers go with it.
 */
export function refusal(status: number, code: string, title: string, headers: Record<string, string> = {}): Response {
  const body = { type: 'about:blank', title, status, code };
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/problem+json', ...headers },
  });
}

/**
 * What the API answers a locked session that asks for anything but storing
 * an object, its own state, unlocking and signing out: 423 with the code
 * `SessionLocked`, as adminapi/handler.go has it. It is not a 401.
 */
export function sessionLocked(): Response {
  return refusal(423, 'SessionLocked', 'The session is locked');
}

/** What unlocking answers a password it does not accept: 403, and the session stays as it was. */
export function wrongPassword(): Response {
  return refusal(403, 'AccessDenied', 'Access denied');
}

/** What unlocking answers too many attempts from one address: 429 with `Retry-After`, and the session stays as it was. */
export function tooManyAttempts(): Response {
  return refusal(429, 'TooManyAttempts', 'Too many attempts', { 'Retry-After': '300' });
}

/**
 * What the API answers a request the deployment's throttle held back
 * (ADR-0059): 429 `Throttled` with `Retry-After` and the kind of limit, as
 * adminapi/handler.go has it.
 */
export function throttled(retryAfter: number | undefined, scope = 'user'): Response {
  const body = { type: 'about:blank', title: 'Too many requests', status: 429, code: 'Throttled', scope };
  const headers: Record<string, string> = { 'Content-Type': 'application/problem+json' };
  if (retryAfter !== undefined) {
    headers['Retry-After'] = String(retryAfter);
  }
  return new Response(JSON.stringify(body), { status: 429, headers });
}

/**
 * Replaces `fetch` with a fake management API. A request nobody registered an
 * answer for gets a 501 problem, so that a test cannot pass by accident.
 */
export function fakeApi(routes: Record<string, Handler> = {}): FakeApi {
  const handlers = new Map<string, Handler>(Object.entries(routes));
  const calls: Call[] = [];

  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : new Request(input, init);
    const url = new URL(request.url);
    const call: Call = {
      method: request.method,
      path: url.pathname.replace(/^\/api\/v1/, ''),
      query: url.searchParams,
      headers: request.headers,
      body: await request.text(),
      credentials: request.credentials,
      signal: request.signal,
    };
    calls.push(call);
    // An exact route first; else one that ends in `*` and begins the path,
    // as `GET /activities/*` answers `GET /activities/<id>`.
    const handler =
      handlers.get(`${call.method} ${call.path}`) ??
      [...handlers].find(
        ([key]) => key.endsWith('*') && `${call.method} ${call.path}`.startsWith(key.slice(0, -1)),
      )?.[1];
    return handler === undefined
      ? problem(501, 'No answer registered', `${call.method} ${call.path}`)
      : handler(call);
  });

  // The upload with progress is made with XMLHttpRequest; here it asks the
  // same fake API, and reports its progress in two steps.
  // Each is kept, so that a test can tell whether it was aborted.
  const xhrs: FakeXHR[] = [];
  class TrackedXHR extends FakeXHR {
    constructor() {
      super();
      xhrs.push(this);
    }
  }
  vi.stubGlobal('XMLHttpRequest', TrackedXHR);

  return {
    calls,
    xhrs,
    callsTo: (method, path) => calls.filter((call) => call.method === method && call.path === path),
    on: (more) => {
      for (const [key, handler] of Object.entries(more)) {
        handlers.set(key, handler);
      }
    },
  };
}

/**
 * Holds every request to `path` (below /api/v1, as `GET /policy-catalogue`
 * is `/policy-catalogue`) until `onHeld`'s release is called - never, for a
 * node that does not answer. A held request given up by the console (its
 * signal aborted) fails as fetch does. Call it after the fake API is made.
 */
export function holdRequests(path: string, onHeld: (release: () => void) => void): void {
  const inner = globalThis.fetch;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (new URL(request.url).pathname.replace(/^\/api\/v1/, '') === path) {
      await new Promise<void>((resolve, reject) => {
        request.signal.addEventListener('abort', () => {
          reject(new DOMException('The request was given up', 'AbortError'));
        });
        onHeld(resolve);
      });
    }
    return inner(request);
  });
}

/** The CSRF token of the session that signedIn starts. */
export const CSRF_TOKEN = 'csrf-token-of-the-test';

/** The build the fake API says it is, in the session answers. */
export const SERVER = { version: '0.7.0', build: '412', commit: '3300281abcde' };

/**
 * Answers for a console that is already signed in: the CSRF token is in
 * sessionStorage and `GET /session` knows the caller.
 */
export function signedIn(routes: Record<string, Handler> = {}): FakeApi {
  window.sessionStorage.setItem('cactusfs.csrf', CSRF_TOKEN);
  return fakeApi({
    'GET /session': () => json(200, { kind: 'user', via: 'session', user: 'alice', server: SERVER }),
    ...routes,
  });
}

/** How a console session stands, as the API tells it in `GET /session`. */
export interface SessionAnswer {
  /** Whether it reached its timeout and is kept for its uploads. */
  locked: boolean;
  /** When it reaches, or reached, its timeout. */
  expiresAt: string;
  /** The latest moment it can stay locked to; absent where sessions never lock. */
  lockEndsAt?: string;
}

/** The answer of `GET /session` for a console session of alice that stands like this. */
export function sessionOf(answer: SessionAnswer): Response {
  return json(200, {
    kind: 'user',
    via: 'session',
    user: 'alice',
    server: SERVER,
    locked: answer.locked,
    expires_at: answer.expiresAt,
    lock_ends_at: answer.lockEndsAt,
  });
}

/**
 * A console session of alice that can lock, as the API has it: what the
 * test says of it is what the routes answer from then on.
 */
export interface FakeSession {
  /**
   * How it stands. `open`: before its timeout. `locked`: past it, with an
   * upload on its way - everything `guarded` answers 423. `ended`: gone -
   * every route answers 401.
   */
  stands: 'open' | 'locked' | 'ended';
  /** When it reaches, or reached, its timeout. */
  expiresAt: string;
  /** The timeout it gets when it is unlocked. */
  expiresAtOnceUnlocked: string;
  /** The password that unlocks it. */
  password: string;
  /** The CSRF token it accepts now: the one of signedIn until it is unlocked, then `csrf-after-unlock-N`. */
  csrfToken: string;
  /** How often it was unlocked. */
  unlocks: number;
  /**
   * `GET /session`, `POST /session/unlock` and `DELETE /session`. Unlocking
   * takes the CSRF token the session has and the password, and answers as
   * the API does: 200 with a new CSRF token and a new timeout, 403 for
   * another password, 401 for a session that has ended.
   */
  routes: Record<string, Handler>;
  /**
   * An operation a locked session may not carry out: answered by `handler`
   * while the session is open, 423 `SessionLocked` while it is locked, and
   * 401 once it has ended.
   */
  guarded: (handler: Handler) => Handler;
  /**
   * Storing an object, which a locked session may do: answered by `handler`
   * unless the session has ended (401). Which CSRF token an upload carried
   * is for the test to look at: one that was sent before an unlock and
   * answered after it carries, rightly, the token of before.
   */
  storing: (handler: Handler) => Handler;
}

/** A fake session that reaches its timeout at `expiresAt`. */
export function fakeSession(expiresAt: string, expiresAtOnceUnlocked: string = expiresAt): FakeSession {
  const ended = () => refusal(401, 'InvalidCredentials', 'Not signed in');
  const session: FakeSession = {
    stands: 'open',
    expiresAt,
    expiresAtOnceUnlocked,
    password: 'correct horse battery staple',
    csrfToken: CSRF_TOKEN,
    unlocks: 0,
    routes: {
      'GET /session': () =>
        session.stands === 'ended'
          ? ended()
          : sessionOf({ locked: session.stands === 'locked', expiresAt: session.expiresAt }),
      'POST /session/unlock': (call) => {
        if (session.stands === 'ended') {
          return ended();
        }
        if (call.headers.get('X-CSRF-Token') !== session.csrfToken) {
          return refusal(403, 'AccessDenied', 'The CSRF token is missing or wrong');
        }
        const body = JSON.parse(call.body) as { password?: unknown };
        if (body.password !== session.password) {
          return wrongPassword();
        }
        session.unlocks += 1;
        session.stands = 'open';
        session.csrfToken = `csrf-after-unlock-${String(session.unlocks)}`;
        session.expiresAt = session.expiresAtOnceUnlocked;
        return json(200, {
          user: 'alice',
          csrf_token: session.csrfToken,
          expires_at: session.expiresAt,
          server: SERVER,
        });
      },
      'DELETE /session': () => {
        if (session.stands === 'ended') {
          return ended();
        }
        session.stands = 'ended';
        return noContent();
      },
    },
    guarded: (handler) => (call) => {
      switch (session.stands) {
        case 'open':
          return handler(call);
        case 'locked':
          return sessionLocked();
        case 'ended':
          return ended();
      }
    },
    storing: (handler) => (call) => (session.stands === 'ended' ? ended() : handler(call)),
  };
  return session;
}

/**
 * As much of XMLHttpRequest as an upload needs, answered by the stubbed
 * fetch. Aborted, it says so and takes no answer any more - as a browser's
 * does.
 */
export class FakeXHR {
  /** True once the console gave the request up. */
  aborted = false;
  /** How often the console asked to give the request up, whether or not it was over by then. */
  abortCalls = 0;
  /** The address the request was opened for. */
  url = '';
  status = 0;
  statusText = '';
  responseText = '';
  responseType = '';
  upload: { onprogress: ((event: { lengthComputable: boolean; loaded: number; total: number }) => void) | null } = {
    onprogress: null,
  };
  onload: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onabort: (() => void) | null = null;
  onloadend: (() => void) | null = null;
  private method = 'GET';
  private ended = false;
  private readonly headers = new Headers();
  private answered = new Headers();

  open(method: string, url: string): void {
    this.method = method;
    this.url = url;
  }

  setRequestHeader(name: string, value: string): void {
    this.headers.set(name, value);
  }

  /** A header of the answer, or null: there is none, or no answer yet. */
  getResponseHeader(name: string): string | null {
    return this.answered.get(name);
  }

  send(body: Blob): void {
    const total = body.size;
    this.upload.onprogress?.({ lengthComputable: true, loaded: Math.floor(total / 2), total });
    void body
      .text()
      .then((text) =>
        globalThis.fetch(
          new Request(new URL(this.url, 'http://localhost'), { method: this.method, headers: this.headers, body: text }),
        ),
      )
      .then(async (response) => {
        const text = await response.text();
        if (this.ended) {
          return;
        }
        this.status = response.status;
        this.statusText = response.statusText;
        this.responseText = text;
        this.answered = response.headers;
        this.end(this.onload);
      })
      .catch(() => {
        if (!this.ended) {
          this.end(this.onerror);
        }
      });
  }

  abort(): void {
    this.abortCalls += 1;
    if (this.ended) {
      return;
    }
    this.aborted = true;
    this.end(this.onabort);
  }

  private end(tell: (() => void) | null): void {
    this.ended = true;
    tell?.();
    this.onloadend?.();
  }
}


/**
 * A server that runs deletions (PLAN Goal AG) with the test's own answer to
 * the deletion of one object: `remove` is asked, in order, for each key a
 * deletion names - or each key `list` gives, for every object of the bucket -
 * as the API's DELETE of one object would be; an answer that is not 2xx is
 * a refusal, counted by the reason the server gives (403: "access denied").
 * The deletion has ended when the console first asks how it stands. `tried`
 * holds every key asked for, in order.
 */
export function serverDeletions(
  bucket: string,
  remove: Handler,
  list: () => string[] = () => [],
): { routes: Record<string, Handler>; tried: string[] } {
  const tried: string[] = [];
  const activities = new Map<string, Record<string, unknown>>();
  const routes: Record<string, Handler> = {
    [`POST /buckets/${bucket}/deletions`]: (call) => {
      const body = JSON.parse(call.body) as { keys?: string[]; all?: boolean };
      const keys = body.all === true ? list() : (body.keys ?? []);
      let deleted = 0;
      const refusals = new Map<string, number>();
      for (const key of keys) {
        tried.push(key);
        const answer = remove({ ...call, method: 'DELETE', path: `/buckets/${bucket}/object`, query: new URLSearchParams({ key }) });
        if (answer.ok) {
          deleted += 1;
        } else {
          const reason = answer.status === 403 ? 'access denied' : 'failed';
          refusals.set(reason, (refusals.get(reason) ?? 0) + 1);
        }
      }
      const id = `${bucket}-${String(activities.size + 1)}`;
      const activity = {
        id,
        node: 'node-a',
        kind: body.all === true ? 'delete-all' : 'delete-keys',
        bucket,
        initiator: { user: 'alice', via: 'console' },
        state: 'running',
        created_at: '2026-12-13T10:00:00Z',
        total: keys.length,
        listed: keys.length,
        deleted,
        failed: keys.length - deleted,
        skipped: 0,
        refusals: [...refusals].map(([reason, count]) => ({ reason, count })),
        threads: 1,
        connections: 0,
        bytes: 0,
        bytes_total: -1,
        may_cancel: true,
      };
      activities.set(id, activity);
      return json(202, activity);
    },
    'GET /activities/*': (call) => {
      const activity = activities.get(call.path.split('/')[2] ?? '');
      if (activity === undefined) {
        return problem(404, 'No such entity');
      }
      activity.state = 'done';
      activity.threads = 0;
      activity.may_cancel = false;
      return json(200, activity);
    },
  };
  return { routes, tried };
}
