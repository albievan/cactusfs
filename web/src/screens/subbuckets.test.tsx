import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { CSRF_TOKEN, json, noContent, refusal, signedIn as signedInNode, type Call, type Handler } from '../test/fakeApi';
import { formatPolicyDocument, MOST_POLICY_BYTES, utf8Bytes } from '../ui/format';
import { SUB_BUCKET_FILTER_DELAY_MS } from '../ui/subBucketPages';
import { BucketDetails, type BucketFacts } from './BucketDetails';
import { BucketPolicySection, SubBucketsSection } from './SubBuckets';

/** One page of sub-buckets, the last: what `GET /buckets/{bucket}/subbucket-pages` answers. */
function subBucketPage(items: unknown[]): Response {
  return json(200, { items });
}

const CREATED = '2026-11-01T00:00:00Z';
const LATER = '2026-11-02T09:30:00Z';

/** The policy of bucket photos the tests begin with. */
const BUCKET_POLICY = {
  Version: '2012-10-17',
  Statement: [{ Effect: 'Allow', Principal: { AWS: ['user/bob'] }, Action: 's3:GetObject', Resource: 'arn:aws:s3:::photos/*' }],
};

/** The policy of sub-bucket reports the tests begin with. */
const SUB_POLICY = {
  Version: '2012-10-17',
  Statement: [
    { Effect: 'Allow', Principal: { AWS: ['user/carol'] }, Action: 's3:GetObject', Resource: 'arn:aws:s3:::photos/reports/*' },
  ],
};

/** A policy as a user types it: indented their own way, its keys in their own order. */
const TYPED = '{\n    "Statement": [],\n    "Version": "2012-10-17"\n}';

/**
 * A policy that is larger than the API takes when indented, and not when
 * compact: 140 statements, about 26 KiB indented and 16 KiB without.
 */
const LARGE_POLICY = {
  Version: '2012-10-17',
  Statement: Array.from({ length: 140 }, (_, i) => ({
    Sid: `s${String(i)}`,
    Effect: 'Allow',
    Action: ['s3:GetObject', 's3:PutObject'],
    Resource: `arn:aws:s3:::photos/reports/${String(i)}/*`,
  })),
};

/** What the API answers when it cannot answer now. */
const UNAVAILABLE = () => refusal(503, 'Unavailable', 'Temporarily unavailable');

/** What the API answers a path it does not know: a node of an older release, during a rolling upgrade. */
const NO_SUCH_ENDPOINT = () => refusal(404, 'NotFound', 'No such endpoint');

const OLDER_NODE_SUB_BUCKETS = 'Sub-buckets are not available on the node that answered (an older release); try again.';
const OLDER_NODE_POLICIES = 'Bucket policies are not available on the node that answered (an older release); try again.';

/**
 * A signed-in node without the policy builder, unless a test says otherwise:
 * its catalogue answers 404 `NotFound`, as a node of a release before the
 * builder does, so the editors here are the JSON editors they were. A
 * bucket's policy is still checked once as it is saved; this node's check
 * finds nothing to say (valid, no statement open), so a save goes on as it
 * did. A sub-bucket's policy is not checked on such a node (none is
 * registered: one asked would be answered 501 and fail the test). The
 * builder, the checks and the questions are tested in bucketpolicy.test.tsx.
 */
function signedIn(routes: Record<string, Handler> = {}) {
  return signedInNode({
    'GET /policy-catalogue': NO_SUCH_ENDPOINT,
    'POST /buckets/photos/policy/validation': () => json(200, { valid: true, faults: [], truncated: false, statements: [] }),
    ...routes,
  });
}

/** A refusal with its code and the detail the API gives. */
function refusedWith(status: number, code: string, title: string, detail: string): Response {
  return new Response(JSON.stringify({ type: 'about:blank', title, status, code, detail }), {
    status,
    headers: { 'Content-Type': 'application/problem+json' },
  });
}

/** A time as the console shows it. */
function when(value: string): string {
  return new Date(value).toLocaleString();
}

function sub(name: string, createdAt = CREATED) {
  return { name, created_at: createdAt };
}

/** Unfolds a part of the details: "Bucket policy" or "Sub-buckets". */
function unfold(name: 'Bucket policy' | 'Sub-buckets') {
  fireEvent.click(screen.getByRole('button', { name }));
}

function typeInto(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

function textOf(label: string): string {
  return (screen.getByLabelText(label) as HTMLTextAreaElement).value;
}

/** That a change was sent as every change of a session is: with the CSRF token and an Idempotency-Key of its own. */
function expectSentAsAChange(call: Call | undefined) {
  expect(call?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
  expect(call?.headers.get('Idempotency-Key')).toMatch(/^[0-9a-f-]{36}$/);
}

/** The hint an editor's text is described by. */
function hintOf(label: string): string {
  const id = screen.getByLabelText(label).getAttribute('aria-describedby') ?? '';
  return document.getElementById(id)?.textContent ?? '';
}

/** That every button styled as one has a hint: on a phone its text folds away. */
function expectEveryButtonHasATitle() {
  for (const control of screen.getAllByRole('button')) {
    if (control.className.includes('btn')) {
      expect(control.getAttribute('title'), control.textContent).toBeTruthy();
    }
  }
}

/**
 * Puts a scrollIntoView in jsdom, which has none, for the test to see it
 * called; restore puts back what was there.
 */
function watchScrollIntoView() {
  const before = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollIntoView');
  const scrollIntoView = vi.fn();
  Object.defineProperty(Element.prototype, 'scrollIntoView', { configurable: true, writable: true, value: scrollIntoView });
  return {
    scrollIntoView,
    restore: () => {
      if (before === undefined) {
        Reflect.deleteProperty(Element.prototype, 'scrollIntoView');
      } else {
        Object.defineProperty(Element.prototype, 'scrollIntoView', before);
      }
    },
  };
}

/** The live region of a sub-bucket's panel that says what was seen of it: always in the page. */
function panelStatus(region: ReturnType<typeof within>): HTMLElement {
  const said = region.getAllByRole('status').find((element: HTMLElement) => element.classList.contains('notice-region'));
  expect(said).toBeDefined();
  return said as HTMLElement;
}

/** The row of a sub-bucket in the list. */
function rowOf(name: string): HTMLTableRowElement {
  return screen.getByRole('button', { name: `Open sub-bucket ${name}` }).closest('tr') as HTMLTableRowElement;
}

const BUCKET_POLICY_LABEL = 'Policy of bucket photos as JSON';
const NEW_SUB_NAME = 'Sub-bucket name';
const NEW_SUB_POLICY = 'Policy of the sub-bucket as JSON (optional)';

describe("the policy and the sub-buckets in a bucket's details", () => {
  it('are folded, and ask the API nothing until they are unfolded', async () => {
    const api = signedIn({
      'GET /buckets/photos/policy': () => json(200, { document: BUCKET_POLICY }),
      'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('reports')]),
    });
    const facts: BucketFacts = {
      bucket: { data: { name: 'photos', created_at: CREATED }, error: null, loading: false, reload: () => undefined },
      usage: {
        data: { object_count: 1, total_size: 3, complete: true, exact: true },
        error: null,
        loading: false,
        reload: () => undefined,
      },
    };
    render(<BucketDetails bucket="photos" facts={facts} />);

    const details = screen.getByRole('region', { name: 'Bucket details' });
    const policy = within(details).getByRole('region', { name: 'Bucket policy' });
    const subs = within(details).getByRole('region', { name: 'Sub-buckets' });
    const policyToggle = within(policy).getByRole('button', { name: 'Bucket policy' });
    const subsToggle = within(subs).getByRole('button', { name: 'Sub-buckets' });
    expect(policyToggle.getAttribute('aria-expanded')).toBe('false');
    expect(subsToggle.getAttribute('aria-expanded')).toBe('false');
    expect(api.calls.filter((call) => call.path.startsWith('/buckets/photos/'))).toHaveLength(0);

    fireEvent.click(subsToggle);
    expect(subsToggle.getAttribute('aria-expanded')).toBe('true');
    expect(await within(subs).findByText('reports')).toBeTruthy();
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
    expect(api.callsTo('GET', '/buckets/photos/policy')).toHaveLength(0);

    fireEvent.click(policyToggle);
    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).toBe(formatPolicyDocument(BUCKET_POLICY));
    });

    // Folded again, what was read is kept: unfolded, it is not asked for again.
    fireEvent.click(subsToggle);
    const body = document.getElementById(subsToggle.getAttribute('aria-controls') ?? '');
    expect(body?.hidden).toBe(true);
    fireEvent.click(subsToggle);
    expect(body?.hidden).toBe(false);
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
  });
});

describe('the policy of a bucket', () => {
  it('is shown as indented JSON', async () => {
    signedIn({ 'GET /buckets/photos/policy': () => json(200, { document: BUCKET_POLICY }) });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');

    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).toBe(JSON.stringify(BUCKET_POLICY, null, 2));
    });
    expect(screen.getByRole('button', { name: 'Remove policy' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says that a bucket has none, and offers nothing to remove', async () => {
    signedIn({ 'GET /buckets/photos/policy': () => json(200, {}) });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');

    expect(await screen.findByText(/This bucket has no policy/)).toBeTruthy();
    expect(textOf(BUCKET_POLICY_LABEL)).toBe('');
    expect(screen.queryByRole('button', { name: 'Remove policy' })).toBeNull();
  });

  it('is saved as typed, with the CSRF token and an Idempotency-Key, and read again', async () => {
    let current: unknown = BUCKET_POLICY;
    const api = signedIn({
      'GET /buckets/photos/policy': () => json(200, { document: current }),
      'PUT /buckets/photos/policy': (call) => {
        current = (JSON.parse(call.body) as { document: unknown }).document;
        return json(200, { document: current });
      },
    });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');
    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).toBe(formatPolicyDocument(BUCKET_POLICY));
    });

    typeInto(BUCKET_POLICY_LABEL, TYPED);
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));

    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/policy')).toHaveLength(2);
    });
    const [put] = api.callsTo('PUT', '/buckets/photos/policy');
    // The document goes as it was typed: the API reads it as sent.
    expect(put?.body).toBe(`{"document":${TYPED}}`);
    expect(put?.headers.get('Content-Type')).toBe('application/json');
    expectSentAsAChange(put);
    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).toBe(formatPolicyDocument({ Statement: [], Version: '2012-10-17' }));
    });
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('shows, next to the editor, why the API refused a document, and keeps what was typed', async () => {
    const detail = 'statement 1: s3:BypassGovernanceRetention cannot be allowed by a bucket policy';
    const api = signedIn({
      'GET /buckets/photos/policy': () => json(200, { document: BUCKET_POLICY }),
      'PUT /buckets/photos/policy': () => refusedWith(400, 'InvalidPolicy', 'Invalid policy', detail),
    });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');
    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).not.toBe('');
    });

    typeInto(BUCKET_POLICY_LABEL, TYPED);
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Invalid policy');
    expect(alert.textContent).toContain(detail);
    // In the editor's own form, under its text.
    expect(alert.closest('form')).toBe(screen.getByLabelText(BUCKET_POLICY_LABEL).closest('form'));
    expect(textOf(BUCKET_POLICY_LABEL)).toBe(TYPED);
    expect(api.callsTo('GET', '/buckets/photos/policy')).toHaveLength(1);
  });

  it('sends nothing that is not a JSON object', async () => {
    const api = signedIn({ 'GET /buckets/photos/policy': () => json(200, {}) });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');
    await screen.findByText(/This bucket has no policy/);

    typeInto(BUCKET_POLICY_LABEL, '{"Version": ');
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));

    expect((await screen.findByRole('alert')).textContent).toContain('The policy is not valid JSON');
    expect(api.callsTo('PUT', '/buckets/photos/policy')).toHaveLength(0);
  });

  it('is removed only once the question is answered yes', async () => {
    let current: unknown = BUCKET_POLICY;
    const api = signedIn({
      'GET /buckets/photos/policy': () => json(200, current === undefined ? {} : { document: current }),
      'DELETE /buckets/photos/policy': () => {
        current = undefined;
        return noContent();
      },
    });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');
    fireEvent.click(await screen.findByRole('button', { name: 'Remove policy' }));

    // Asked, and nothing sent; cancelled, nothing sent either.
    const question = screen.getByRole('group', { name: 'Remove the policy of bucket photos?' });
    fireEvent.click(within(question).getByRole('button', { name: 'Cancel' }));
    expect(api.callsTo('DELETE', '/buckets/photos/policy')).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: 'Remove policy' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, remove policy' }));

    expect(await screen.findByText(/This bucket has no policy/)).toBeTruthy();
    const deletes = api.callsTo('DELETE', '/buckets/photos/policy');
    expect(deletes).toHaveLength(1);
    expectSentAsAChange(deletes[0]);
    expect(textOf(BUCKET_POLICY_LABEL)).toBe('');
  });

  it('says that a caller may not read it, without an alert', async () => {
    signedIn({ 'GET /buckets/photos/policy': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');

    expect(await screen.findByText(/You may not read the policy of this bucket/)).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says in the hint of its editor that spaces count against the 20 KiB', async () => {
    signedIn({ 'GET /buckets/photos/policy': () => json(200, { document: BUCKET_POLICY }) });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');
    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).toBe(formatPolicyDocument(BUCKET_POLICY));
    });

    expect(hintOf(BUCKET_POLICY_LABEL)).toBe(
      'Sent as typed: spaces and line breaks count towards the 20 KiB a policy may have.',
    );
  });

  it('opens compact when indented it would be larger than 20 KiB, sends it unchanged never, and changed as shown', async () => {
    expect(utf8Bytes(formatPolicyDocument(LARGE_POLICY))).toBeGreaterThan(MOST_POLICY_BYTES);
    expect(utf8Bytes(JSON.stringify(LARGE_POLICY))).toBeLessThanOrEqual(MOST_POLICY_BYTES);
    const api = signedIn({
      'GET /buckets/photos/policy': () => json(200, { document: LARGE_POLICY }),
      'PUT /buckets/photos/policy': () => json(200, { document: LARGE_POLICY }),
    });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');

    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).toBe(JSON.stringify(LARGE_POLICY));
    });
    expect(hintOf(BUCKET_POLICY_LABEL)).toContain('Shown without indentation: indented, it would be larger than 20 KiB.');
    expect(hintOf(BUCKET_POLICY_LABEL)).toContain('spaces and line breaks count towards the 20 KiB');

    // Unchanged, it is not sent (ADR-0032 Decision 5).
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));
    expect(await screen.findByText('Nothing has changed, so there is nothing to save.')).toBeDefined();
    expect(api.callsTo('PUT', '/buckets/photos/policy')).toHaveLength(0);

    // Changed, it is sent as shown: compact.
    const changed = JSON.stringify(LARGE_POLICY).replace('"Sid":"s0"', '"Sid":"first"');
    typeInto(BUCKET_POLICY_LABEL, changed);
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/buckets/photos/policy')).toHaveLength(1);
    });
    const [put] = api.callsTo('PUT', '/buckets/photos/policy');
    expect(put?.body).toBe(`{"document":${changed}}`);
    expect(utf8Bytes(put?.body ?? '')).toBeLessThan(MOST_POLICY_BYTES + '{"document":}'.length);
  });

  it('shows a failed reading again above the editor, which keeps what it showed', async () => {
    const api = signedIn({
      'GET /buckets/photos/policy': () => json(200, { document: BUCKET_POLICY }),
      'PUT /buckets/photos/policy': () => json(200, { document: BUCKET_POLICY }),
    });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');
    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).toBe(formatPolicyDocument(BUCKET_POLICY));
    });

    api.on({ 'GET /buckets/photos/policy': UNAVAILABLE });
    typeInto(BUCKET_POLICY_LABEL, TYPED);
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Temporarily unavailable');
    expect(api.callsTo('PUT', '/buckets/photos/policy')).toHaveLength(1);
    const editor = screen.getByLabelText(BUCKET_POLICY_LABEL);
    expect(alert.compareDocumentPosition(editor) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(textOf(BUCKET_POLICY_LABEL)).toBe(TYPED);
    expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy();
  });
});

describe('the list of sub-buckets', () => {
  it('asks for a page at a time, and the next page with Load more', async () => {
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.get('start_after') === 'b'
          ? subBucketPage([sub('c')])
          : json(200, { items: [sub('a'), sub('b')], next_start_after: 'b' }),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    await screen.findByRole('table');
    const [first] = api.callsTo('GET', '/buckets/photos/subbucket-pages');
    expect(first?.query.get('limit')).toBe('100');
    expect(first?.query.has('start_after')).toBe(false);
    expect(first?.query.has('prefix')).toBe(false);
    expect(rowOf('a')).toBeTruthy();
    expect(screen.queryByText('c')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await waitFor(() => {
      expect(rowOf('c')).toBeTruthy();
    });
    const second = api.callsTo('GET', '/buckets/photos/subbucket-pages')[1];
    expect(second?.query.get('start_after')).toBe('b');
    // The rows read before stay; the last page has no Load more.
    expect(rowOf('a')).toBeTruthy();
    expect(rowOf('b')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expectEveryButtonHasATitle();
  });

  it('says why the next page could not be read, and asks again', async () => {
    let refuse = true;
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': (call) => {
        if (call.query.get('start_after') !== 'a') {
          return json(200, { items: [sub('a')], next_start_after: 'a' });
        }
        return refuse ? UNAVAILABLE() : subBucketPage([sub('b')]);
      },
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Temporarily unavailable');
    refuse = false;
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    await waitFor(() => {
      expect(rowOf('b')).toBeTruthy();
    });
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(3);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('asks for the names that begin with what is typed in the filter', async () => {
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.get('prefix') === 'rep' ? subBucketPage([sub('reports')]) : subBucketPage([sub('reports'), sub('scans')]),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    await screen.findByRole('table');
    expect(rowOf('scans')).toBeTruthy();
    // What is typed is asked for once the typing stops, not at every key.
    const asked = () =>
      api.callsTo('GET', '/buckets/photos/subbucket-pages').filter((call) => call.query.has('prefix')).length;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      fireEvent.change(screen.getByRole('searchbox', { name: 'Names beginning with' }), { target: { value: 're' } });
      await vi.advanceTimersByTimeAsync(SUB_BUCKET_FILTER_DELAY_MS - 100);
      fireEvent.change(screen.getByRole('searchbox', { name: 'Names beginning with' }), { target: { value: 'rep' } });
      await vi.advanceTimersByTimeAsync(SUB_BUCKET_FILTER_DELAY_MS - 100);
      expect(asked()).toBe(0);
      await vi.advanceTimersByTimeAsync(100);
    } finally {
      vi.useRealTimers();
    }
    await waitFor(() => {
      expect(screen.queryByText('scans')).toBeNull();
    });
    expect(asked()).toBe(1);
    expect(rowOf('reports')).toBeTruthy();
    const calls = api.callsTo('GET', '/buckets/photos/subbucket-pages');
    expect(calls[calls.length - 1]?.query.get('prefix')).toBe('rep');

    api.on({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([]) });
    fireEvent.change(screen.getByRole('searchbox', { name: 'Names beginning with' }), { target: { value: 'x' } });
    expect(await screen.findByText('There are no sub-buckets you may see whose names begin with x.')).toBeTruthy();
  });

  it('shows each by name and when it was made, in a grid that is cards on a phone', async () => {
    signedIn({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('reports'), sub('scans', LATER)]) });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    const table = await screen.findByRole('table');
    expect(within(table).getAllByRole('columnheader').map((th) => th.textContent)).toEqual(['Name', 'Created', 'Actions']);
    // A grid that is not kept a grid: on a phone each row is a card, its
    // cells labelled with their headings.
    expect(table.className).toContain('grid');
    expect(table.className).not.toContain('grid-keep');
    for (const cell of within(table).getAllByRole('cell')) {
      expect(cell.getAttribute('data-label')).not.toBeNull();
    }
    const reports = rowOf('reports');
    expect(reports.querySelector('td[data-label="Name"]')?.textContent).toBe('reports');
    expect(reports.querySelector('td[data-label="Created"]')?.textContent).toBe(when(CREATED));
    expect(rowOf('scans').querySelector('td[data-label="Created"]')?.textContent).toBe(when(LATER));
    // The buttons say what they do on a phone too, where their text folds away.
    const open = within(reports).getByRole('button', { name: 'Open sub-bucket reports' });
    // It opens the sub-bucket: its policy, and the sub-buckets inside it (ADR-0039).
    expect(open.querySelector('.btn-text')?.textContent).toBe('Open');
    expect(open.getAttribute('title')).not.toBeNull();
    expect(screen.getByText(/A bucket may have any number of them/)).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says that there is none the caller may see', async () => {
    signedIn({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([]) });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    expect(await screen.findByText('There are no sub-buckets you may see.')).toBeTruthy();
    expect(screen.queryByRole('table')).toBeNull();
    expect(screen.getByRole('button', { name: 'Create sub-bucket' })).toBeTruthy();
  });

  it('shows a failed reading again above the list it had, and asks again', async () => {
    let listed = [sub('reports'), sub('scans')];
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage(listed),
      'DELETE /buckets/photos/subbuckets/reports': () => {
        listed = [sub('scans')];
        return noContent();
      },
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByRole('table');

    // The deletion is done; reading the list after it is not.
    api.on({ 'GET /buckets/photos/subbucket-pages': UNAVAILABLE });
    fireEvent.click(within(rowOf('reports')).getByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Temporarily unavailable');
    // What was read before stays, under the failure.
    const table = screen.getByRole('table');
    expect(alert.compareDocumentPosition(table) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Open sub-bucket scans' })).toBeTruthy();

    api.on({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage(listed) });
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: 'Open sub-bucket reports' })).toBeNull();
    });
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says, without an alert, that a caller refused (403) may not see the sub-buckets', async () => {
    signedIn({ 'GET /buckets/photos/subbucket-pages': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    expect(await screen.findByText('You may not see the sub-buckets of this bucket.')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('table')).toBeNull();
    expect(screen.queryByText('Access denied')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  });
});

describe('creating a sub-bucket', () => {
  it('sends its policy as typed, with the CSRF token and an Idempotency-Key, and lists it', async () => {
    let listed = [] as ReturnType<typeof sub>[];
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage(listed),
      'PUT /buckets/photos/subbuckets/reports': (call) => {
        listed = [sub('reports')];
        return json(200, { ...sub('reports'), policy: (JSON.parse(call.body) as { policy: unknown }).policy });
      },
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByText('There are no sub-buckets you may see.');
    // The rule of a name is said where it is typed.
    const name = screen.getByLabelText(NEW_SUB_NAME);
    const rule = document.getElementById(name.getAttribute('aria-describedby') ?? '');
    expect(rule?.textContent).toContain('1 to 63 lower-case letters, digits and hyphens');

    typeInto(NEW_SUB_NAME, 'reports');
    typeInto(NEW_SUB_POLICY, TYPED);
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));

    expect(await screen.findByRole('button', { name: 'Open sub-bucket reports' })).toBeTruthy();
    const puts = api.callsTo('PUT', '/buckets/photos/subbuckets/reports');
    expect(puts).toHaveLength(1);
    expect(puts[0]?.body).toBe(`{"policy":${TYPED}}`);
    expectSentAsAChange(puts[0]);
    expect((screen.getByLabelText(NEW_SUB_NAME) as HTMLInputElement).value).toBe('');
    expect(textOf(NEW_SUB_POLICY)).toBe('');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('sends no policy when none is typed', async () => {
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage([]),
      'PUT /buckets/photos/subbuckets/scans': () => json(200, sub('scans')),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByText('There are no sub-buckets you may see.');

    typeInto(NEW_SUB_NAME, 'scans');
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));

    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(2);
    });
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/scans')[0]?.body).toBe('{}');
    // Create only (PLAN Goal U): a sub-bucket the list could not show is never replaced.
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/scans')[0]?.headers.get('If-None-Match')).toBe('*');
    expect(await screen.findByText('Sub-bucket scans created.')).toBeTruthy();
  });

  it('says that a sub-bucket is there already, and that it was left as it is (PLAN Goal U)', async () => {
    signedIn({
      // A caller who may create sub-buckets and not list them.
      'GET /buckets/photos/subbucket-pages': () => refusal(403, 'AccessDenied', 'Access denied'),
      'PUT /buckets/photos/subbuckets/scans': () => refusal(412, 'SubBucketExists', 'The sub-bucket is there already'),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    typeInto(NEW_SUB_NAME, 'scans');
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Sub-bucket scans is there already: it was left as it is.');
  });

  it.each([
    {
      status: 409,
      code: 'TooManySubBuckets',
      title: 'Too many sub-buckets',
      detail: 'the bucket has 10 sub-buckets',
      said: 'Bucket photos has 10 sub-buckets already, the most a bucket may have while a node of an older release remains: finish the upgrade, or delete one, before creating reports.',
    },
    {
      status: 400,
      code: 'InvalidArgument',
      title: 'Invalid argument',
      detail: 'not a sub-bucket name',
      said: 'reports is not a name a sub-bucket can have: 1 to 63 lower-case letters',
    },
    {
      status: 400,
      code: 'InvalidPolicy',
      title: 'Invalid policy',
      detail: 'statement 1: resource arn:aws:s3:::photos/* is not of the sub-bucket reports',
      said: 'The policy of reports was refused, and nothing was created.',
    },
  ])('says why the API refused it: $status $code', async ({ status, code, title, detail, said }) => {
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage([]),
      'PUT /buckets/photos/subbuckets/reports': () => refusedWith(status, code, title, detail),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByText('There are no sub-buckets you may see.');

    typeInto(NEW_SUB_NAME, 'reports');
    typeInto(NEW_SUB_POLICY, TYPED);
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain(said);
    // The API's own words too.
    expect(alert.textContent).toContain(detail);
    expect(alert.closest('form')).toBe(screen.getByLabelText(NEW_SUB_NAME).closest('form'));
    // What was typed is kept, and nothing is listed.
    expect((screen.getByLabelText(NEW_SUB_NAME) as HTMLInputElement).value).toBe('reports');
    expect(textOf(NEW_SUB_POLICY)).toBe(TYPED);
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
  });

  it('does not send a name that is in the list already: that would replace its policy', async () => {
    const api = signedIn({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('reports')]) });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByRole('table');

    typeInto(NEW_SUB_NAME, 'reports');
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));

    expect((await screen.findByRole('alert')).textContent).toContain('Sub-bucket reports is there already');
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/reports')).toHaveLength(0);
  });

  it('does not send a name the address cannot carry', async () => {
    const api = signedIn({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([]) });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByText('There are no sub-buckets you may see.');

    typeInto(NEW_SUB_NAME, '..');
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));

    expect((await screen.findByRole('alert')).textContent).toContain('Name the sub-bucket');
    expect(api.calls.filter((call) => call.method === 'PUT')).toHaveLength(0);
  });
});

describe("a sub-bucket's policy", () => {
  /** The API of bucket photos with sub-bucket reports, whose policy the test changes. */
  function withReports() {
    let policy: unknown = SUB_POLICY;
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('reports')]),
      'GET /buckets/photos/subbuckets/reports': () =>
        json(200, policy === undefined ? sub('reports') : { ...sub('reports'), policy }),
      'PUT /buckets/photos/subbuckets/reports': (call) => {
        policy = (JSON.parse(call.body) as { policy?: unknown }).policy;
        return json(200, policy === undefined ? sub('reports') : { ...sub('reports'), policy });
      },
    });
    return api;
  }

  const LABEL = 'Policy of sub-bucket reports as JSON';

  async function openReports() {
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const region = await screen.findByRole('region', { name: 'Sub-bucket reports' });
    await waitFor(() => {
      expect(textOf(LABEL)).not.toBe('');
    });
    return within(region);
  }

  it('is shown, and saved as typed', async () => {
    const api = withReports();
    const region = await openReports();
    expect(textOf(LABEL)).toBe(formatPolicyDocument(SUB_POLICY));
    expect(region.getByText(/^Created /).textContent).toContain(`Created ${when(CREATED)}.`);

    typeInto(LABEL, TYPED);
    fireEvent.click(region.getByRole('button', { name: 'Save policy' }));

    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbuckets/reports')).toHaveLength(2);
    });
    const [put] = api.callsTo('PUT', '/buckets/photos/subbuckets/reports');
    expect(put?.body).toBe(`{"policy":${TYPED}}`);
    expectSentAsAChange(put);
    // Its time of creation is the one shown: nothing was made anew.
    expect(region.queryByText(/was created again/)).toBeNull();
    expect(panelStatus(region).textContent).toBe('');
  });

  it('shows why the API refused a document, next to the editor', async () => {
    const detail = 'statement 1: a sub-bucket policy cannot deny s3:ListBucket';
    const api = withReports();
    api.on({ 'PUT /buckets/photos/subbuckets/reports': () => refusedWith(400, 'InvalidPolicy', 'Invalid policy', detail) });
    const region = await openReports();

    typeInto(LABEL, TYPED);
    fireEvent.click(region.getByRole('button', { name: 'Save policy' }));

    const alert = await region.findByRole('alert');
    expect(alert.textContent).toContain(detail);
    expect(alert.closest('form')).toBe(screen.getByLabelText(LABEL).closest('form'));
    expect(textOf(LABEL)).toBe(TYPED);
  });

  it('is removed, once asked, by a PUT without a policy', async () => {
    const api = withReports();
    const region = await openReports();

    fireEvent.click(region.getByRole('button', { name: 'Remove policy' }));
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/reports')).toHaveLength(0);
    expect(region.getByRole('group', { name: 'Remove the policy of sub-bucket reports?' })).toBeTruthy();
    fireEvent.click(region.getByRole('button', { name: 'Yes, remove policy' }));

    expect(await region.findByText(/It has no policy of its own/)).toBeTruthy();
    const [put] = api.callsTo('PUT', '/buckets/photos/subbuckets/reports');
    expect(put?.body).toBe('{}');
    expectSentAsAChange(put);
    expect(textOf(LABEL)).toBe('');
    expect(region.queryByRole('button', { name: 'Remove policy' })).toBeNull();
  });

  it('closes', async () => {
    withReports();
    const region = await openReports();
    fireEvent.click(region.getByRole('button', { name: 'Close' }));
    expect(screen.queryByRole('region', { name: 'Sub-bucket reports' })).toBeNull();
  });

  it.each([
    {
      change: 'a Save',
      act: (region: ReturnType<typeof within>) => {
        typeInto(LABEL, TYPED);
        fireEvent.click(region.getByRole('button', { name: 'Save policy' }));
      },
      sent: `{"policy":${TYPED}}`,
      policySaid: 'the policy just saved is weighed for them with that of the bucket.',
    },
    {
      change: 'a Remove',
      act: (region: ReturnType<typeof within>) => {
        fireEvent.click(region.getByRole('button', { name: 'Remove policy' }));
        fireEvent.click(region.getByRole('button', { name: 'Yes, remove policy' }));
      },
      sent: '{}',
      policySaid: 'it has no policy of its own.',
    },
  ])('says plainly, after $change, that the sub-bucket was created again since it was shown', async ({ act, sent, policySaid }) => {
    const api = withReports();
    // Someone else deletes reports; the PUT of this panel creates it anew.
    api.on({
      'PUT /buckets/photos/subbuckets/reports': (call) => {
        const policy = (JSON.parse(call.body) as { policy?: unknown }).policy;
        const made = policy === undefined ? sub('reports', LATER) : { ...sub('reports', LATER), policy };
        api.on({ 'GET /buckets/photos/subbuckets/reports': () => json(200, made) });
        return json(200, made);
      },
    });
    const region = await openReports();

    // The live region is there, empty, before there is anything to say.
    const said = panelStatus(region);
    expect(said.textContent).toBe('');

    act(region);

    await waitFor(() => {
      expect(said.textContent).toContain(
        `Sub-bucket reports was created again (${when(LATER)}) after it was shown here; it may have been deleted meanwhile.`,
      );
    });
    // Said as seen: not as caused by this change, and nothing is advised as if it were.
    expect(said.textContent).not.toContain('this change');
    expect(said.textContent).not.toContain('Delete it');
    expect(said.textContent).toContain('The keys of bucket photos under "reports/" are its objects');
    expect(said.textContent).toContain(policySaid);
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/reports')[0]?.body).toBe(sent);
    // The panel shows the sub-bucket as it is now.
    await waitFor(() => {
      expect(region.getByText(/^Created /).textContent).toContain(`Created ${when(LATER)}.`);
    });
  });

  it('says that a sub-bucket that is gone is not there any more (404 NoSuchSubBucket)', async () => {
    withReports().on({
      'GET /buckets/photos/subbuckets/reports': () =>
        refusedWith(404, 'NoSuchSubBucket', 'No such sub-bucket', 'there is no sub-bucket reports'),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const region = within(await screen.findByRole('region', { name: 'Sub-bucket reports' }));

    const alert = await region.findByRole('alert');
    expect(alert.textContent).toContain('Sub-bucket reports is not there any more.');
    expect(alert.textContent).toContain('there is no sub-bucket reports');
    expect(alert.textContent).not.toContain('older release');
    expect(region.getByRole('button', { name: 'Try again' })).toBeTruthy();
    expect(region.getByRole('button', { name: 'Close' })).toBeTruthy();
    expect(region.queryByLabelText(LABEL)).toBeNull();
  });

  it('says, without an alert, that a caller may not read it (403), and still offers the editor and Remove', async () => {
    const api = withReports();
    api.on({ 'GET /buckets/photos/subbuckets/reports': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const region = within(await screen.findByRole('region', { name: 'Sub-bucket reports' }));

    expect(await region.findByText(/You may not read the policy of this sub-bucket/)).toBeTruthy();
    expect(region.queryByRole('alert')).toBeNull();
    expect(region.queryByText('Access denied')).toBeNull();
    expect(textOf(LABEL)).toBe('');
    expect(region.getByRole('button', { name: 'Save policy' })).toBeTruthy();
    expect(region.getByRole('button', { name: 'Remove policy' })).toBeTruthy();
    expect(region.queryByRole('button', { name: 'Try again' })).toBeNull();

    // With no time shown, nothing can be told of a re-creation: none is said.
    fireEvent.click(region.getByRole('button', { name: 'Remove policy' }));
    fireEvent.click(region.getByRole('button', { name: 'Yes, remove policy' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/buckets/photos/subbuckets/reports')).toHaveLength(1);
    });
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/reports')[0]?.body).toBe('{}');
    // Read again once the answer was looked at.
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbuckets/reports')).toHaveLength(2);
    });
    expect(panelStatus(region).textContent).toBe('');
  });

  it('takes the keyboard to its heading when opened, and back to its row when closed', async () => {
    const scrolling = watchScrollIntoView();
    try {
      withReports();
      render(<SubBucketsSection bucket="photos" />);
      unfold('Sub-buckets');
      const opener = await screen.findByRole('button', { name: 'Open sub-bucket reports' });
      fireEvent.click(opener);
      const region = within(await screen.findByRole('region', { name: 'Sub-bucket reports' }));
      const heading = region.getByRole('heading', { name: 'Sub-bucket reports' });

      await waitFor(() => {
        expect(document.activeElement).toBe(heading);
      });
      expect(heading.getAttribute('tabindex')).toBe('-1');
      expect(scrolling.scrollIntoView).toHaveBeenCalled();

      fireEvent.click(region.getByRole('button', { name: 'Close' }));
      expect(screen.queryByRole('region', { name: 'Sub-bucket reports' })).toBeNull();
      expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Open sub-bucket reports' }));
    } finally {
      scrolling.restore();
    }
  });

  it('gives the keyboard to the list when closed after its row has gone', async () => {
    const api = withReports();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const region = within(await screen.findByRole('region', { name: 'Sub-bucket reports' }));
    await waitFor(() => {
      expect(textOf(LABEL)).not.toBe('');
    });

    // The list read after the save no longer has reports: someone else deleted it.
    api.on({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('scans')]) });
    typeInto(LABEL, TYPED);
    fireEvent.click(region.getByRole('button', { name: 'Save policy' }));
    await screen.findByRole('button', { name: 'Open sub-bucket scans' });
    expect(screen.queryByRole('button', { name: 'Open sub-bucket reports' })).toBeNull();

    fireEvent.click(region.getByRole('button', { name: 'Close' }));
    const list = screen.getByRole('region', { name: 'Sub-buckets of bucket photos' });
    expect(list.contains(screen.getByRole('table'))).toBe(true);
    expect(document.activeElement).toBe(list);
  });

  it('gives the keyboard to the named list when the sub-bucket whose panel is open is deleted', async () => {
    const api = withReports();
    api.on({
      'DELETE /buckets/photos/subbuckets/reports': () => {
        api.on({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('scans')]) });
        return noContent();
      },
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    await screen.findByRole('region', { name: 'Sub-bucket reports' });

    fireEvent.click(within(rowOf('reports')).getByRole('button', { name: 'Delete' }));
    const yes = screen.getByRole('button', { name: 'Yes, delete' });
    yes.focus();
    fireEvent.click(yes);

    await waitFor(() => {
      expect(screen.queryByRole('region', { name: 'Sub-bucket reports' })).toBeNull();
    });
    await screen.findByRole('button', { name: 'Open sub-bucket scans' });
    const list = screen.getByRole('region', { name: 'Sub-buckets of bucket photos' });
    expect(document.activeElement).toBe(list);
    expect(document.activeElement).not.toBe(document.body);
  });
});

describe('the buttons of the opened sections', () => {
  it('each have a hint, questions included', async () => {
    signedIn({
      'GET /buckets/photos/policy': () => json(200, { document: BUCKET_POLICY }),
      'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('reports')]),
      'GET /buckets/photos/subbuckets/reports': () => json(200, { ...sub('reports'), policy: SUB_POLICY }),
    });
    render(
      <>
        <BucketPolicySection bucket="photos" />
        <SubBucketsSection bucket="photos" />
      </>,
    );
    unfold('Bucket policy');
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const region = within(await screen.findByRole('region', { name: 'Sub-bucket reports' }));
    await waitFor(() => {
      expect(textOf('Policy of sub-bucket reports as JSON')).not.toBe('');
    });
    await waitFor(() => {
      expect(textOf(BUCKET_POLICY_LABEL)).not.toBe('');
    });
    expectEveryButtonHasATitle();

    // Asked, the questions' own buttons have hints too.
    fireEvent.click(region.getByRole('button', { name: 'Remove policy' }));
    fireEvent.click(within(rowOf('reports')).getByRole('button', { name: 'Delete' }));
    expect(screen.getAllByRole('group')).toHaveLength(2);
    expectEveryButtonHasATitle();
  });
});

describe('deleting a sub-bucket', () => {
  it('asks first, then deletes it and lists what is left', async () => {
    let listed = [sub('reports'), sub('scans')];
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage(listed),
      'DELETE /buckets/photos/subbuckets/reports': () => {
        listed = [sub('scans')];
        return noContent();
      },
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByRole('table');

    fireEvent.click(within(rowOf('reports')).getByRole('button', { name: 'Delete' }));
    expect(api.callsTo('DELETE', '/buckets/photos/subbuckets/reports')).toHaveLength(0);
    expect(
      screen.getByRole('group', { name: 'Delete sub-bucket reports? Its keys are not deleted with it.' }),
    ).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    await waitFor(() => {
      expect(screen.queryByRole('button', { name: 'Open sub-bucket reports' })).toBeNull();
    });
    expect(screen.getByRole('button', { name: 'Open sub-bucket scans' })).toBeTruthy();
    const deletes = api.callsTo('DELETE', '/buckets/photos/subbuckets/reports');
    expect(deletes).toHaveLength(1);
    expectSentAsAChange(deletes[0]);
  });

  it('explains that one that is not empty is not deleted (409 SubBucketNotEmpty)', async () => {
    signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('reports')]),
      'DELETE /buckets/photos/subbuckets/reports': () =>
        refusedWith(409, 'SubBucketNotEmpty', 'Sub-bucket not empty', 'the sub-bucket is not empty'),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByRole('table');

    fireEvent.click(within(rowOf('reports')).getByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Sub-bucket reports is not empty');
    expect(alert.textContent).toContain('"reports/"');
    expect(alert.textContent).toContain('or a sub-bucket inside it');
    expect(alert.textContent).toContain('delete them, and the sub-buckets inside it, first');
    expect(alert.textContent).toContain('the sub-bucket is not empty');
    expect(screen.getByRole('button', { name: 'Open sub-bucket reports' })).toBeTruthy();
  });
});

describe('deleting a sub-bucket that is gone', () => {
  it('says that it is not there any more (404 NoSuchSubBucket), and lists what is there', async () => {
    let listed = [sub('reports')];
    const api = signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage(listed),
      'DELETE /buckets/photos/subbuckets/reports': () => {
        listed = [];
        return refusedWith(404, 'NoSuchSubBucket', 'No such sub-bucket', 'there is no sub-bucket reports');
      },
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByRole('table');

    fireEvent.click(within(rowOf('reports')).getByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Sub-bucket reports is not there any more.');
    expect(alert.textContent).toContain('there is no sub-bucket reports');
    expect(alert.textContent).not.toContain('older release');
    expect(await screen.findByText('There are no sub-buckets you may see.')).toBeTruthy();
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(2);
  });
});

describe('a node of an older release (404 NotFound)', () => {
  it('is said of the list of sub-buckets, which is asked for again', async () => {
    const api = signedIn({ 'GET /buckets/photos/subbucket-pages': NO_SUCH_ENDPOINT });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain(OLDER_NODE_SUB_BUCKETS);
    expect(alert.textContent).toContain('No such endpoint');

    // Asked again, the request may reach a node that has the route.
    api.on({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([sub('reports')]) });
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByRole('button', { name: 'Open sub-bucket reports' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('is said of the policy of a bucket', async () => {
    signedIn({ 'GET /buckets/photos/policy': NO_SUCH_ENDPOINT });
    render(<BucketPolicySection bucket="photos" />);
    unfold('Bucket policy');

    expect((await screen.findByRole('alert')).textContent).toContain(OLDER_NODE_POLICIES);
    expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy();
  });

  it('is said of a change, too', async () => {
    signedIn({
      'GET /buckets/photos/subbucket-pages': () => subBucketPage([]),
      'PUT /buckets/photos/subbuckets/reports': NO_SUCH_ENDPOINT,
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    await screen.findByText('There are no sub-buckets you may see.');

    typeInto(NEW_SUB_NAME, 'reports');
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));

    expect((await screen.findByRole('alert')).textContent).toContain(OLDER_NODE_SUB_BUCKETS);
  });

  it('is not said of a bucket that is not there (404 NoSuchBucket)', async () => {
    signedIn({ 'GET /buckets/photos/subbucket-pages': () => refusal(404, 'NoSuchBucket', 'No such bucket') });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('No such bucket');
    expect(alert.textContent).not.toContain('older release');
  });
});

describe('the sub-buckets inside a sub-bucket (ADR-0039)', () => {
  /** Bucket photos with reports, reports/q1 inside it and nothing inside q1; the depth the deployment allows. */
  function nested(maxDepth: number | null = 15) {
    return signedIn({
      'GET /settings/sub-buckets': () =>
        maxDepth === null ? refusal(503, 'Unavailable', 'Below level 12') : json(200, { max_depth: maxDepth }),
      'GET /buckets/photos/subbucket-pages': (call) => {
        switch (call.query.get('parent')) {
          case null:
            return subBucketPage([sub('reports')]);
          case 'reports':
            return subBucketPage([{ ...sub('q1'), path: 'reports/q1' }]);
          default:
            return subBucketPage([]);
        }
      },
      'GET /buckets/photos/subbuckets/reports': () => json(200, sub('reports')),
      'GET /buckets/photos/subbuckets/reports%2Fq1': () => json(200, { ...sub('q1'), path: 'reports/q1' }),
      'PUT /buckets/photos/subbuckets/reports%2Fq1%2Fjan': () => json(200, { ...sub('jan'), path: 'reports/q1/jan' }),
      'DELETE /buckets/photos/subbuckets/reports%2Fq1': () => noContent(),
    });
  }

  /** Opens a sub-bucket from the list of the bucket and unfolds the sub-buckets inside it. */
  async function openNested(path: string) {
    const region = within(await screen.findByRole('region', { name: `Sub-bucket ${path}` }));
    fireEvent.click(region.getByRole('button', { name: `Sub-buckets inside ${path}` }));
    // The list, its filter and the form that makes one inside it.
    const list = await screen.findByRole('region', { name: `Sub-buckets inside ${path}` });
    return within(list.closest('.nested-sub-buckets') as HTMLElement);
  }

  it('are folded in its details until asked for, then read with the sub-bucket as their parent', async () => {
    const api = nested();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    await screen.findByRole('region', { name: 'Sub-bucket reports' });
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages').some((call) => call.query.has('parent'))).toBe(false);
    // A first-level sub-bucket needs no breadcrumb: the bucket is above it.
    expect(screen.queryByRole('navigation', { name: 'Where sub-bucket reports is' })).toBeNull();

    const inside = await openNested('reports');
    expect(await inside.findByText('q1')).toBeDefined();
    const read = api.callsTo('GET', '/buckets/photos/subbucket-pages').find((call) => call.query.has('parent'));
    expect(read?.query.get('parent')).toBe('reports');
    expect(read?.query.get('limit')).toBe('100');
    expect(inside.getByRole('button', { name: 'Open sub-bucket reports/q1' })).toBeDefined();
  });

  it('are opened in its place, with a breadcrumb back up, their address carrying the path as one segment', async () => {
    const api = nested();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const inside = await openNested('reports');
    fireEvent.click(await inside.findByRole('button', { name: 'Open sub-bucket reports/q1' }));

    const panel = within(await screen.findByRole('region', { name: 'Sub-bucket reports/q1' }));
    // `/` in {name} is sent as %2F: one path segment, never a path of the API.
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbuckets/reports%2Fq1')).toHaveLength(1);
    });
    expect(panel.getByText(/objects' resource name/).textContent).toContain('arn:aws:s3:::photos/reports/q1/*');
    const crumbs = panel.getByRole('navigation', { name: 'Where sub-bucket reports/q1 is' });
    expect(crumbs.textContent).toBe('photos › reports › q1');
    expect(within(crumbs).getByText('q1').getAttribute('aria-current')).toBe('location');

    fireEvent.click(within(crumbs).getByRole('button', { name: 'reports' }));
    expect(await screen.findByRole('region', { name: 'Sub-bucket reports' })).toBeDefined();
    expect(screen.queryByRole('region', { name: 'Sub-bucket reports/q1' })).toBeNull();
  });

  it('are made inside it while its depth is below the deployment’s, by their whole path', async () => {
    const api = nested(3);
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    fireEvent.click(await (await openNested('reports')).findByRole('button', { name: 'Open sub-bucket reports/q1' }));
    const inside = await openNested('reports/q1');

    const create = within(
      (await inside.findByRole('heading', { name: 'Create a sub-bucket inside reports/q1' })).closest('section') as HTMLElement,
    );
    fireEvent.change(create.getByLabelText('Sub-bucket name'), { target: { value: 'jan' } });
    fireEvent.click(create.getByRole('button', { name: 'Create sub-bucket' }));

    expect(await create.findByText('Sub-bucket reports/q1/jan created.')).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/subbuckets/reports%2Fq1%2Fjan');
    expectSentAsAChange(put);
    expect(put?.headers.get('If-None-Match')).toBe('*');
    expect(put?.body).toBe('{}');
  });

  it('are not offered to be made inside one at the deployment’s depth, which says so', async () => {
    nested(2);
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const first = await openNested('reports');
    // reports is at level 1 of 2: one can be made inside it.
    expect(await first.findByRole('heading', { name: 'Create a sub-bucket inside reports' })).toBeDefined();
    fireEvent.click(first.getByRole('button', { name: 'Open sub-bucket reports/q1' }));
    const inside = await openNested('reports/q1');

    expect(
      await inside.findByText(
        'Sub-bucket reports/q1 is at level 2, the deepest this deployment allows (Settings › Sub-buckets): nothing can be made inside it.',
      ),
    ).toBeDefined();
    expect(inside.queryByRole('heading', { name: /^Create a sub-bucket/ })).toBeNull();
    expect(await inside.findByText('There are no sub-buckets you may see inside reports/q1.')).toBeDefined();
  });

  it('are offered to be made where the depth cannot be read: the API decides', async () => {
    nested(null);
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const inside = await openNested('reports');
    expect(await inside.findByRole('heading', { name: 'Create a sub-bucket inside reports' })).toBeDefined();
  });

  it('says why one is not made: too deep, or the sub-bucket it was to be made in gone', async () => {
    const api = nested();
    api.on({
      'PUT /buckets/photos/subbuckets/reports%2Fq1%2Fjan': () => refusal(400, 'SubBucketTooDeep', 'Too deep'),
      'PUT /buckets/photos/subbuckets/reports%2Fq2': () => refusal(404, 'NoSuchParentSubBucket', 'No such parent'),
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const reports = await openNested('reports');
    const createInReports = within(
      (await reports.findByRole('heading', { name: 'Create a sub-bucket inside reports' })).closest('section') as HTMLElement,
    );
    fireEvent.change(createInReports.getByLabelText('Sub-bucket name'), { target: { value: 'q2' } });
    fireEvent.click(createInReports.getByRole('button', { name: 'Create sub-bucket' }));
    expect((await createInReports.findByRole('alert')).textContent).toContain(
      'Sub-bucket reports is not there any more: nothing was created inside it.',
    );

    fireEvent.click(reports.getByRole('button', { name: 'Open sub-bucket reports/q1' }));
    const q1 = await openNested('reports/q1');
    const createInQ1 = within(
      (await q1.findByRole('heading', { name: 'Create a sub-bucket inside reports/q1' })).closest('section') as HTMLElement,
    );
    fireEvent.change(createInQ1.getByLabelText('Sub-bucket name'), { target: { value: 'jan' } });
    fireEvent.click(createInQ1.getByRole('button', { name: 'Create sub-bucket' }));
    expect((await createInQ1.findByRole('alert')).textContent).toContain(
      'reports/q1/jan would be deeper than this deployment allows sub-buckets to nest',
    );
  });

  it('are deleted by their whole path', async () => {
    const api = nested();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const inside = await openNested('reports');
    await inside.findByText('q1');
    fireEvent.click(within(inside.getByText('q1').closest('tr') as HTMLElement).getByRole('button', { name: 'Delete' }));
    fireEvent.click(inside.getByRole('button', { name: 'Yes, delete' }));
    await waitFor(() => {
      expect(api.callsTo('DELETE', '/buckets/photos/subbuckets/reports%2Fq1')).toHaveLength(1);
    });
    expectSentAsAChange(api.callsTo('DELETE', '/buckets/photos/subbuckets/reports%2Fq1')[0]);
  });
});

describe('the sub-buckets inside a sub-bucket with no limit of depth (ADR-0047, PLAN AP.8)', () => {
  /** The chain l1/l2/…/l19 of bucket photos, one sub-bucket a level; nothing inside l19 until one is made. */
  const CHAIN = Array.from({ length: 19 }, (_, index) => `l${String(index + 1)}`);
  const pathAt = (depth: number) => CHAIN.slice(0, depth).join('/');

  /** The sub-bucket a request's path names, its `/` sent as %2F. */
  function answerFor(call: Call): Response {
    const path = decodeURIComponent(call.path.slice('/buckets/photos/subbuckets/'.length));
    return json(200, { ...sub(path.split('/').pop() ?? path), path });
  }

  /** A deployment whose setting is `settings`, with the chain above. */
  function deep(settings: object) {
    return signedIn({
      'GET /settings/sub-buckets': () => json(200, settings),
      'GET /buckets/photos/subbucket-pages': (call) => {
        const parent = call.query.get('parent');
        const depth = parent === null ? 0 : parent.split('/').length;
        const name = CHAIN[depth];
        if (name === undefined) {
          return subBucketPage([]);
        }
        return subBucketPage([depth === 0 ? sub(name) : { ...sub(name), path: pathAt(depth + 1) }]);
      },
      'GET /buckets/photos/subbuckets/*': answerFor,
      'PUT /buckets/photos/subbuckets/*': answerFor,
    });
  }

  /** Opens the sub-buckets of the chain down to `depth`, one level after the other, and unfolds those inside the last. */
  async function openDownTo(depth: number) {
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: `Open sub-bucket ${pathAt(1)}` }));
    for (let level = 1; level < depth; level += 1) {
      const region = within(await screen.findByRole('region', { name: `Sub-bucket ${pathAt(level)}` }));
      fireEvent.click(region.getByRole('button', { name: `Sub-buckets inside ${pathAt(level)}` }));
      const list = within(await screen.findByRole('region', { name: `Sub-buckets inside ${pathAt(level)}` }));
      fireEvent.click(await list.findByRole('button', { name: `Open sub-bucket ${pathAt(level + 1)}` }));
    }
    const region = within(await screen.findByRole('region', { name: `Sub-bucket ${pathAt(depth)}` }));
    fireEvent.click(region.getByRole('button', { name: `Sub-buckets inside ${pathAt(depth)}` }));
    const list = await screen.findByRole('region', { name: `Sub-buckets inside ${pathAt(depth)}` });
    return within(list.closest('.nested-sub-buckets') as HTMLElement);
  }

  it('makes a sub-bucket at level 20 inside one at level 19', async () => {
    const api = deep({ max_depth: 15, unlimited: true });
    const inside = await openDownTo(19);

    const create = within(
      (await inside.findByRole('heading', { name: `Create a sub-bucket inside ${pathAt(19)}` })).closest('section') as HTMLElement,
    );
    expect(inside.queryByText(/the deepest this deployment allows/)).toBeNull();
    fireEvent.change(create.getByLabelText(NEW_SUB_NAME), { target: { value: 'l20' } });
    fireEvent.click(create.getByRole('button', { name: 'Create sub-bucket' }));

    expect(await create.findByText(`Sub-bucket ${pathAt(19)}/l20 created.`)).toBeDefined();
    const put = api.callsTo('PUT', `/buckets/photos/subbuckets/${encodeURIComponent(`${pathAt(19)}/l20`)}`);
    expect(put).toHaveLength(1);
    expectSentAsAChange(put[0]);
    // The sub-buckets inside the one at level 19 are read with its whole path (ADR-0047).
    expect(
      api.callsTo('GET', '/buckets/photos/subbucket-pages').some((call) => call.query.get('parent') === pathAt(19)),
    ).toBe(true);
  });

  it('still offers nothing inside a sub-bucket at a set depth of 15', async () => {
    deep({ max_depth: 15 });
    const inside = await openDownTo(15);
    expect(
      await inside.findByText(
        `Sub-bucket ${pathAt(15)} is at level 15, the deepest this deployment allows (Settings › Sub-buckets): nothing can be made inside it.`,
      ),
    ).toBeDefined();
    expect(inside.queryByRole('heading', { name: /^Create a sub-bucket/ })).toBeNull();
  });
});

describe('folders that are not sub-buckets (Albie, 2026-12-18)', () => {
  /** One page of a level's listing, as `GET /buckets/{bucket}/objects` answers it. */
  function listing(commonPrefixes: string[], truncated = false): Response {
    return json(200, { objects: [], common_prefixes: commonPrefixes, truncated, access_included: false });
  }

  /**
   * Bucket photos, whose uploads made the folders reports/ (a sub-bucket),
   * inventory/ and tenant-logos/, and Uploads/ and a.b/, which no sub-bucket
   * can be named; inside reports, q1/ (a sub-bucket) and drafts/. Making one
   * a sub-bucket lists it among the sub-buckets.
   */
  function withFolders(more: Record<string, Handler> = {}) {
    const registered = new Map<string, string[]>([
      ['', ['reports']],
      ['reports', ['q1']],
    ]);
    const made = (path: string) => {
      const slash = path.lastIndexOf('/');
      const parent = slash < 0 ? '' : path.slice(0, slash);
      registered.set(parent, [...(registered.get(parent) ?? []), path.slice(slash + 1)].sort());
    };
    const api = signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
      'GET /buckets/photos/subbucket-pages': (call) => {
        const parent = call.query.get('parent') ?? '';
        const prefix = call.query.get('prefix') ?? '';
        return subBucketPage(
          (registered.get(parent) ?? [])
            .filter((name) => name.startsWith(prefix))
            .map((name) => (parent === '' ? sub(name) : { ...sub(name), path: `${parent}/${name}` })),
        );
      },
      'GET /buckets/photos/subbuckets/reports': () => json(200, sub('reports')),
      'GET /buckets/photos/objects': (call) =>
        call.query.get('prefix') === 'reports/'
          ? listing(['reports/drafts/', 'reports/q1/'])
          : listing(['Uploads/', 'a.b/', 'inventory/', 'reports/', 'tenant-logos/']),
      'PUT /buckets/photos/subbuckets/inventory': () => {
        made('inventory');
        return json(200, sub('inventory'));
      },
      'PUT /buckets/photos/subbuckets/reports%2Fdrafts': () => {
        made('reports/drafts');
        return json(200, { ...sub('drafts'), path: 'reports/drafts' });
      },
      ...more,
    });
    return { api, made };
  }

  async function folders(name = 'Folders that are not sub-buckets') {
    return within(await screen.findByRole('region', { name }));
  }

  function folderNames(region: ReturnType<typeof within>): string[] {
    const items: HTMLElement[] = region.queryAllByRole('listitem');
    return items.map((item) => item.textContent.replace('Make it a sub-bucket', '').trim());
  }

  it('lists the folders of the bucket whose names a sub-bucket can have, though none is a sub-bucket', async () => {
    const { api } = withFolders({ 'GET /buckets/photos/subbucket-pages': () => subBucketPage([]) });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    // Albie's bucket: no sub-bucket registered, the folders made by uploads shown below.
    await screen.findByText('There are no sub-buckets you may see.');
    const region = await folders();
    expect(folderNames(region)).toEqual(['inventory/', 'reports/', 'tenant-logos/']);
    expect(region.getByText(/A folder is made by uploads and has no policy of its own/)).toBeDefined();
    // The first page of the bucket's top level, by the delimiter.
    const [read] = api.callsTo('GET', '/buckets/photos/objects');
    expect(read?.query.get('delimiter')).toBe('/');
    expect(read?.query.has('prefix')).toBe(false);
    expect(read?.query.get('limit')).toBe('1000');
    expectEveryButtonHasATitle();
  });

  it('does not list a folder that is a sub-bucket again, nor one no sub-bucket can be named', async () => {
    withFolders();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    expect(await screen.findByRole('button', { name: 'Open sub-bucket reports' })).toBeDefined();
    const region = await folders();
    expect(folderNames(region)).toEqual(['inventory/', 'tenant-logos/']);
    expect(region.queryByText(/Uploads/)).toBeNull();
    expect(region.queryByText(/a\.b/)).toBeNull();
    expect(region.queryByRole('button', { name: 'Make it a sub-bucket: reports' })).toBeNull();
  });

  it('makes a folder a sub-bucket with no policy, create only, and then lists it among the sub-buckets', async () => {
    const { api } = withFolders();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    const region = await folders();
    fireEvent.click(region.getByRole('button', { name: 'Make it a sub-bucket: inventory' }));

    expect(await screen.findByRole('button', { name: 'Open sub-bucket inventory' })).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/subbuckets/inventory');
    expectSentAsAChange(put);
    expect(put?.headers.get('If-None-Match')).toBe('*');
    expect(put?.body).toBe('{}');
    expect(await region.findByText('inventory is a sub-bucket now: its objects are where they were.')).toBeDefined();
    await waitFor(() => {
      expect(folderNames(region)).toEqual(['tenant-logos/']);
    });
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('counts a folder that is a sub-bucket already (412 or 409 SubBucketExists) as made', async () => {
    const { made } = withFolders({
      'PUT /buckets/photos/subbuckets/tenant-logos': () => {
        made('tenant-logos');
        return refusal(409, 'SubBucketExists', 'Sub-bucket exists');
      },
      'PUT /buckets/photos/subbuckets/inventory': () => {
        made('inventory');
        return refusal(412, 'SubBucketExists', 'Sub-bucket exists');
      },
    });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    const region = await folders();
    fireEvent.click(region.getByRole('button', { name: 'Make it a sub-bucket: tenant-logos' }));
    expect(await screen.findByRole('button', { name: 'Open sub-bucket tenant-logos' })).toBeDefined();
    fireEvent.click(region.getByRole('button', { name: 'Make it a sub-bucket: inventory' }));
    expect(await screen.findByRole('button', { name: 'Open sub-bucket inventory' })).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says why a folder was not made a sub-bucket (403), and keeps offering it', async () => {
    withFolders({ 'PUT /buckets/photos/subbuckets/inventory': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    const region = await folders();
    fireEvent.click(region.getByRole('button', { name: 'Make it a sub-bucket: inventory' }));
    expect((await region.findByRole('alert')).textContent).toContain(
      'You may not create sub-buckets in bucket photos: inventory stays a folder.',
    );
    expect(folderNames(region)).toEqual(['inventory/', 'tenant-logos/']);
    expect(screen.queryByRole('button', { name: 'Open sub-bucket inventory' })).toBeNull();
  });

  it('shows the folders beginning with the filter, as it does the sub-buckets', async () => {
    withFolders();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    expect(folderNames(await folders())).toEqual(['inventory/', 'tenant-logos/']);
    typeInto('Names beginning with', 'ten');
    await waitFor(
      () => {
        expect(screen.queryByRole('button', { name: 'Make it a sub-bucket: inventory' })).toBeNull();
      },
      { timeout: SUB_BUCKET_FILTER_DELAY_MS * 8 },
    );
    expect(screen.getByRole('button', { name: 'Make it a sub-bucket: tenant-logos' })).toBeDefined();
    typeInto('Names beginning with', 'zz');
    await waitFor(
      () => {
        expect(screen.queryByRole('region', { name: 'Folders that are not sub-buckets' })).toBeNull();
      },
      { timeout: SUB_BUCKET_FILTER_DELAY_MS * 8 },
    );
  });

  it('says that there may be more folders when the first page of the listing is not the last', async () => {
    withFolders({ 'GET /buckets/photos/objects': () => listing(['inventory/'], true) });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    const region = await folders();
    expect(folderNames(region)).toEqual(['inventory/']);
    expect(region.getByText(/there may be more folders/)).toBeDefined();
  });

  it('shows no folders to a caller who may not list the bucket (403), and says nothing of it', async () => {
    const { api } = withFolders({ 'GET /buckets/photos/objects': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    expect(await screen.findByRole('button', { name: 'Open sub-bucket reports' })).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(1);
    });
    expect(screen.queryByRole('region', { name: 'Folders that are not sub-buckets' })).toBeNull();
    expect(screen.queryByText(/could not be read/)).toBeNull();
  });

  it('lists the folders inside a sub-bucket, and makes one a sub-bucket inside it by its whole path', async () => {
    const { api } = withFolders();
    render(<SubBucketsSection bucket="photos" />);
    unfold('Sub-buckets');
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket reports' }));
    const panel = within(await screen.findByRole('region', { name: 'Sub-bucket reports' }));
    fireEvent.click(panel.getByRole('button', { name: 'Sub-buckets inside reports' }));

    const region = await folders('Folders inside reports that are not sub-buckets');
    expect(folderNames(region)).toEqual(['drafts/']);
    expect(api.callsTo('GET', '/buckets/photos/objects').some((call) => call.query.get('prefix') === 'reports/')).toBe(true);
    fireEvent.click(region.getByRole('button', { name: 'Make it a sub-bucket: reports/drafts' }));

    expect(await panel.findByRole('button', { name: 'Open sub-bucket reports/drafts' })).toBeDefined();
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/reports%2Fdrafts')[0]?.headers.get('If-None-Match')).toBe('*');
  });
});
