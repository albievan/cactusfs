import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { CSRF_TOKEN, json, refusal, signedIn, type Handler } from '../test/fakeApi';
import { withEntry } from './TargetScope';
import { TargetsScreen, testWords } from './TargetsScreen';

const CREATED = '2026-12-01T00:00:00Z';
const TEST_ID = '0123456789abcdef0123456789abcdef';

function target(name: string, kind: 'webhook' | 'nats' | 's3', buckets: string[] = ['photos']) {
  return {
    name,
    kind,
    endpoint: kind === 'nats' ? 'tls://nats.example.com:4222' : 'https://hooks.example.com:8443',
    endpoint_path_set: kind === 'webhook',
    buckets,
    audit: false,
    auth: { mode: kind === 's3' ? 'sigv4' : 'none' },
    secret_set: false,
    signing_key_set: kind === 'webhook',
    references: 0,
    created_at: CREATED,
    updated_at: CREATED,
    ...(kind === 's3' ? { region: 'us-east-1' } : {}),
  };
}

const TARGETS = [target('hooks', 'webhook'), target('stream', 'nats'), target('site-b', 's3')];

/** The answers for the three targets: the list, each, and how each stands. */
function routes(more: Record<string, Handler> = {}): Record<string, Handler> {
  const answers: Record<string, Handler> = { 'GET /targets': () => json(200, TARGETS) };
  for (const one of TARGETS) {
    answers[`GET /targets/${one.name}`] = () => json(200, one);
    answers[`GET /targets/${one.name}/status`] = () => json(200, { name: one.name, state: 'ok', pending: 0, lost: 0, rejected: 0 });
  }
  return { ...answers, ...more };
}

/** The tree of photos: its first level, and what is in 2026. */
function subBucketPages(): Handler {
  const tree: Record<string, string[]> = { '': ['2026', 'archive'], '2026': ['june'], archive: [], '2026/june': [] };
  return (call) => {
    const parent = call.query.get('parent') ?? '';
    const names = tree[parent] ?? [];
    return json(200, { items: names.map((name) => ({ name, path: parent === '' ? name : `${parent}/${name}`, created_at: CREATED })) });
  };
}

describe('the scope of a target (ADR-0056)', () => {
  it('adds an entry once, covers a sub-bucket by its bucket or an outer one, and lets a bucket take the place of its sub-buckets', () => {
    expect(withEntry([], 'photos/2026')).toEqual({ entries: ['photos/2026'], said: 'Added photos/2026.' });
    expect(withEntry(['photos/2026'], 'photos/2026').said).toBe('photos/2026 is listed already.');
    expect(withEntry(['photos'], 'photos/2026')).toEqual({
      entries: ['photos'],
      said: 'photos/2026 is covered already: the whole of bucket photos is listed.',
    });
    expect(withEntry(['photos/2026'], 'photos/2026/june').said).toBe('photos/2026/june is covered already: photos/2026 is listed.');
    expect(withEntry(['photos/2026/june', 'logs'], 'photos/2026')).toEqual({
      entries: ['logs', 'photos/2026'],
      said: 'Added photos/2026, which covers photos/2026/june.',
    });
    expect(withEntry(['photos/2026', 'photos/archive', 'logs'], 'photos')).toEqual({
      entries: ['logs', 'photos'],
      said: 'Added bucket photos whole, which covers photos/2026, photos/archive.',
    });
    // A bucket whose name begins another's is another bucket.
    expect(withEntry(['photos-old/a'], 'photos').entries).toEqual(['photos-old/a', 'photos']);
  });

  it('chooses a sub-bucket from the tree and adds it to the field, and offers no tree to a deployment replicated to', async () => {
    const api = signedIn(
      routes({
        'GET /buckets': () => json(200, [{ name: 'photos', created_at: CREATED }]),
        'GET /buckets/photos/subbucket-pages': subBucketPages(),
        'PUT /targets/hooks': (call) => json(200, { target: { ...TARGETS[0], ...(JSON.parse(call.body) as object) } }),
      }),
    );
    render(<TargetsScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Edit target hooks' }));
    const panel = within(screen.getByRole('heading', { name: 'Target hooks' }).closest('section') as HTMLElement);
    // Nothing is read until the tree is asked for.
    expect(api.callsTo('GET', '/buckets')).toHaveLength(0);
    fireEvent.click(panel.getByRole('button', { name: 'Choose from the tree of sub-buckets' }));
    const bucket = (await panel.findByLabelText('Bucket')) as HTMLSelectElement;
    fireEvent.change(bucket, { target: { value: 'photos' } });
    const tree = panel.getByRole('tree', { name: 'Where in bucket photos the target is told from' });
    const root = within(tree).getByRole('treeitem', { name: 'photos' });
    fireEvent.click(root.querySelector(':scope > .sbt-row > .sbt-toggle') as HTMLElement);
    const sub = await within(tree).findByRole('treeitem', { name: '2026' });
    fireEvent.click(sub.querySelector(':scope > .sbt-row') as HTMLElement);
    fireEvent.click(panel.getByRole('button', { name: 'Add photos/2026' }));
    const field = panel.getByLabelText('Buckets that may use it') as HTMLInputElement;
    // photos was listed whole, which covers the sub-bucket: nothing is added.
    expect(field.value).toBe('photos');
    expect(panel.getByText('photos/2026 is covered already: the whole of bucket photos is listed.')).toBeDefined();
    // Without the bucket the sub-bucket is added, and sent.
    fireEvent.change(field, { target: { value: '' } });
    fireEvent.click(panel.getByRole('button', { name: 'Add photos/2026' }));
    expect(field.value).toBe('photos/2026');
    fireEvent.click(panel.getByRole('button', { name: 'Save target' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/targets/hooks')).toHaveLength(1);
    });
    expect((JSON.parse(api.callsTo('PUT', '/targets/hooks')[0]?.body ?? '{}') as { buckets: string[] }).buckets).toEqual(['photos/2026']);

    fireEvent.click(screen.getByRole('button', { name: 'Edit target site-b' }));
    const replicated = within(screen.getByRole('heading', { name: 'Target site-b' }).closest('section') as HTMLElement);
    expect(replicated.queryByRole('button', { name: 'Choose from the tree of sub-buckets' })).toBeNull();
    expect(replicated.getByText(/given whole buckets and patterns only/)).toBeDefined();
  });

  it('says so when the buckets may not be listed', async () => {
    signedIn(routes({ 'GET /buckets': () => refusal(403, 'AccessDenied', 'Access denied') }));
    render(<TargetsScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Edit target hooks' }));
    fireEvent.click(screen.getAllByRole('button', { name: 'Choose from the tree of sub-buckets' })[0] as HTMLElement);
    expect(await screen.findByText('You may not list the buckets: type the names in the field.')).toBeDefined();
  });
});

describe('a test of a target (ADR-0056)', () => {
  it('is offered for a webhook and a NATS server, not a deployment, and is sent as a change with no body', async () => {
    const api = signedIn(routes({ 'POST /targets/hooks/test': () => json(200, { result: 'ok', test_id: TEST_ID, took_ms: 120 }) }));
    render(<TargetsScreen />);
    expect(await screen.findByRole('button', { name: 'Test target hooks' })).toBeDefined();
    expect(screen.getByRole('button', { name: 'Test target stream' })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Test target site-b' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Test target hooks' }));
    expect(await screen.findByText(`Target hooks took the test message in 120 ms (test ID ${TEST_ID}).`)).toBeDefined();
    const [sent] = api.callsTo('POST', '/targets/hooks/test');
    expect(sent?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
    expect(sent?.headers.get('Content-Type')).toBe('application/json');
    expect(sent?.body).toBe('');
  });

  it('says the class of a failure with its hint, and never more of the target', () => {
    expect(testWords('hooks', { result: 'failed', class: 'auth', test_id: TEST_ID, took_ms: 30 })).toBe(
      `The test of target hooks failed: auth. The target does not take the credential (a 401 or 403, a token refused): nothing is passed until it is put right. (test ID ${TEST_ID})`,
    );
    expect(testWords('hooks', { result: 'failed', class: 'later-class', test_id: '', took_ms: 0 })).toBe(
      'The test of target hooks failed: later-class.',
    );
  });

  it.each([
    [
      'too many tests',
      () => refusal(429, 'TooManyRequests', 'Too many requests', { 'Retry-After': '42' }),
      'Too many tests for now: nothing was sent. Try again in 42 s.',
    ],
    ['who may not', () => refusal(403, 'AccessDenied', 'Access denied'), 'You may not test target hooks.'],
    [
      'no leader, or an older one',
      () => refusal(503, 'ServiceUnavailable', 'Temporarily unavailable'),
      /The node that leads could not run the test now/,
    ],
    ['an older node', () => refusal(404, 'NotFound', 'No such endpoint'), /Tests of targets are not available on the node that answered/],
  ])('says %s in words', async (_name, answer, words) => {
    signedIn(routes({ 'POST /targets/hooks/test': answer }));
    render(<TargetsScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Test target hooks' }));
    expect(await screen.findByText(words)).toBeDefined();
  });

  it('is offered in the panel of a saved target, and leads to the target\'s records in the audit log', async () => {
    const api = signedIn(routes({ 'POST /targets/stream/test': () => json(200, { result: 'failed', class: 'no_stream', test_id: TEST_ID, took_ms: 9 }) }));
    render(<TargetsScreen />);
    const link = (await screen.findByRole('link', { name: 'Audit records of target hooks' })) as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('#/audit?resource=arn%3Acactusfs%3Aadmin%3A%3A%3Atarget%2Fhooks');
    expect(link.getAttribute('title')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Edit target stream' }));
    const panel = within(screen.getByRole('heading', { name: 'Target stream' }).closest('section') as HTMLElement);
    // A change typed and not saved is not what would be tested.
    fireEvent.change(panel.getByLabelText('Subject'), { target: { value: 'other.subject' } });
    expect((panel.getByRole('button', { name: 'Test' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(panel.getByLabelText('Subject'), { target: { value: '' } });
    expect((panel.getByRole('button', { name: 'Test' }) as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(panel.getByRole('button', { name: 'Test' }));
    expect(await screen.findByText(/The test of target stream failed: no_stream\./)).toBeDefined();
    expect(api.callsTo('POST', '/targets/stream/test')).toHaveLength(1);
  });

  it('defines a target and tests it at once, and offers no test to a deployment replicated to', async () => {
    const api = signedIn(
      routes({
        'GET /targets/fresh': () => refusal(404, 'NoSuchEntity', 'No such entity'),
        'PUT /targets/fresh': (call) => json(200, { target: { ...target('fresh', 'webhook'), ...(JSON.parse(call.body) as object) } }),
        'POST /targets/fresh/test': () => json(200, { result: 'failed', class: 'connect', test_id: TEST_ID, took_ms: 5000 }),
      }),
    );
    render(<TargetsScreen />);
    const define = within(
      (await screen.findByRole('heading', { name: 'Define a target' })).closest('section') as HTMLElement,
    );
    fireEvent.change(define.getByLabelText('Name'), { target: { value: 'fresh' } });
    fireEvent.change(define.getByLabelText('Endpoint'), { target: { value: 'https://hooks.example.com/in' } });
    fireEvent.click(define.getByRole('button', { name: 'Define and test' }));
    expect(await screen.findByText(/The test of target fresh failed: connect\./)).toBeDefined();
    expect(api.callsTo('PUT', '/targets/fresh')).toHaveLength(1);
    expect(api.callsTo('POST', '/targets/fresh/test')).toHaveLength(1);
    fireEvent.change(define.getByLabelText('Kind'), { target: { value: 's3' } });
    expect(define.queryByRole('button', { name: 'Define and test' })).toBeNull();
  });
});
