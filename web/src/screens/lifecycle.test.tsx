import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import type { LifecycleRule } from '../api/client';
import { CSRF_TOKEN, json, noContent, refusal, signedIn, type Call } from '../test/fakeApi';
import { DAYS_RULE, DELETE_OR_MARKERS, LIFECYCLE_SAVED, LifecycleSection, NOTHING_TO_DO, sentenceOf } from './Lifecycle';

/** One page of sub-buckets, the last: what `GET /buckets/{bucket}/subbucket-pages` answers. */
function subBucketPage(items: unknown[]): Response {
  return json(200, { items });
}

/** What the API answers a caller it does not tell, or does not let change. */
const DENIED = () => refusal(403, 'AccessDenied', 'Access denied');

/** A refusal with its code and the detail the API gives. */
function refusedWith(status: number, code: string, title: string, detail: string): Response {
  return new Response(JSON.stringify({ type: 'about:blank', title, status, code, detail }), {
    status,
    headers: { 'Content-Type': 'application/problem+json' },
  });
}

/** That a change was sent as every change of a session is: with the CSRF token and an Idempotency-Key of its own. */
function expectSentAsAChange(call: Call | undefined) {
  expect(call?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
  expect(call?.headers.get('Idempotency-Key')).toMatch(/^[0-9a-f-]{36}$/);
}

/** The body of a request, read as JSON. */
function bodyOf(call: Call | undefined): unknown {
  return JSON.parse(call?.body ?? 'null') as unknown;
}

/** That every button styled as one has a hint: on a phone its text folds away. */
function expectEveryButtonHasATitle() {
  for (const control of screen.getAllByRole('button')) {
    if (control.className.includes('btn')) {
      expect(control.getAttribute('title'), control.textContent).toBeTruthy();
    }
  }
}

const PHOTOS: LifecycleRule = {
  id: 'photos',
  enabled: true,
  prefix: 'photos/',
  expiration_days: 30,
  noncurrent_days: 90,
  abort_incomplete_days: 7,
};

const LOGS: LifecycleRule = { id: 'logs', enabled: false, prefix: 'logs/', expiration_days: 1 };

function unfold() {
  fireEvent.click(screen.getByRole('button', { name: 'Lifecycle' }));
}

function list() {
  return screen.getByRole('list', { name: 'Lifecycle rules of bucket photos' });
}

function rowOf(name: string): HTMLElement {
  const row = within(list())
    .getAllByRole('listitem')
    .find((item) => item.textContent.includes(name));
  if (row === undefined) {
    throw new Error(`no row for ${name}`);
  }
  return row;
}

function form() {
  return screen.getByRole('form');
}

function typeIn(label: string, value: string) {
  fireEvent.change(within(form()).getByLabelText(label), { target: { value } });
}

describe('the sentence of a lifecycle rule', () => {
  it.each<[string, LifecycleRule, string]>([
    [
      'everything a rule does, in a folder',
      PHOTOS,
      'Objects in photos/ are deleted 30 days after they are written; old versions are removed 90 days after they are replaced; unfinished uploads are aborted after 7 days.',
    ],
    [
      'the whole bucket, when there is no prefix',
      { enabled: true, expiration_days: 1 },
      'Objects in the whole bucket are deleted 1 day after they are written.',
    ],
    [
      'a prefix that is not a folder',
      { enabled: true, prefix: 'tmp', expiration_date: '2027-03-01' },
      'Objects whose keys begin with tmp are deleted on 2027-03-01 (at midnight UTC).',
    ],
    [
      'no deletion of objects',
      { enabled: true, prefix: 'logs/', noncurrent_days: 2, expired_object_delete_marker: true },
      'In logs/, delete markers that are the only version left are removed; old versions are removed 2 days after they are replaced.',
    ],
    ['uploads alone, of the whole bucket', { enabled: true, abort_incomplete_days: 7 }, 'In the whole bucket, unfinished uploads are aborted after 7 days.'],
    ['a rule that does nothing', { enabled: true, prefix: 'x/' }, 'In x/, the rule does nothing.'],
    [
      'large numbers, grouped',
      { enabled: true, expiration_days: 100000 },
      'Objects in the whole bucket are deleted 100,000 days after they are written.',
    ],
  ])('says %s', (_, rule, sentence) => {
    expect(sentenceOf(rule)).toBe(sentence);
  });
});

describe('the lifecycle rules of a bucket', () => {
  it('are folded until asked for, then shown a sentence each, with a switch, Edit and Remove', async () => {
    const api = signedIn({ 'GET /buckets/photos/lifecycle': () => json(200, { rules: [PHOTOS, LOGS] }) });
    render(<LifecycleSection bucket="photos" />);
    expect(api.callsTo('GET', '/buckets/photos/lifecycle')).toHaveLength(0);

    unfold();
    await screen.findByRole('list', { name: 'Lifecycle rules of bucket photos' });
    expect(within(list()).getAllByRole('listitem')).toHaveLength(2);
    expect(rowOf('photos').textContent).toContain(sentenceOf(PHOTOS));
    expect(rowOf('logs').textContent).toContain('Objects in logs/ are deleted 1 day after they are written.');
    expect((within(rowOf('photos')).getByRole('switch', { name: 'photos is on' }) as HTMLInputElement).checked).toBe(true);
    expect((within(rowOf('logs')).getByRole('switch', { name: 'logs is on' }) as HTMLInputElement).checked).toBe(false);
    expect(within(rowOf('photos')).getByRole('button', { name: 'Edit photos' })).toBeDefined();
    expect(within(rowOf('photos')).getByRole('button', { name: 'Remove' })).toBeDefined();
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expectEveryButtonHasATitle();
  });

  it('names a rule without an ID by its place in the list', async () => {
    signedIn({ 'GET /buckets/photos/lifecycle': () => json(200, { rules: [{ enabled: true, abort_incomplete_days: 3 }] }) });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Lifecycle rules of bucket photos' });
    expect(within(rowOf('Rule 1')).getByRole('switch', { name: 'Rule 1 is on' })).toBeDefined();
  });

  it('says that a bucket has none', async () => {
    signedIn({ 'GET /buckets/photos/lifecycle': () => json(200, { rules: [] }) });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    expect(await screen.findByText(/This bucket has no lifecycle rules/)).toBeDefined();
    expect(screen.queryByRole('list', { name: 'Lifecycle rules of bucket photos' })).toBeNull();
  });

  it('says in a line, without an alert, that the caller may not see them', async () => {
    signedIn({ 'GET /buckets/photos/lifecycle': DENIED });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    expect(await screen.findByText('You may not see the lifecycle rules of this bucket.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add rule' })).toBeNull();
  });

  it('adds a rule built in the form, sending the whole list as a change', async () => {
    const api = signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [LOGS] }),
      'PUT /buckets/photos/lifecycle': (call) => json(200, bodyOf(call)),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    typeIn('Rule name (optional)', 'photos');
    fireEvent.click(within(form()).getByRole('radio', { name: 'A folder' }));
    typeIn('Folder', 'photos/');
    fireEvent.click(within(form()).getByRole('radio', { name: 'After a number of days' }));
    typeIn('Days after an object is written', '30');
    typeIn('Remove old versions after (days)', '90');
    typeIn('Abort unfinished uploads after (days)', '7');
    // The sentence of the rule is shown as it is built.
    expect(form().textContent).toContain(sentenceOf(PHOTOS));
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    expect(await screen.findByText(LIFECYCLE_SAVED)).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/lifecycle');
    expectSentAsAChange(put);
    expect(bodyOf(put)).toEqual({ rules: [LOGS, PHOTOS] });
    expect(screen.queryByRole('form')).toBeNull();
    expect(rowOf('photos').textContent).toContain(sentenceOf(PHOTOS));
    // The keyboard goes back to the button that opened the form.
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Add rule' }));
  });

  it('fills the form from the presets, and scopes a rule to a chosen sub-bucket', async () => {
    const api = signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [] }),
      'GET /buckets/photos/subbucket-pages': () =>
        subBucketPage([
          { name: 'raw', created_at: '2026-11-01T00:00:00Z' },
          { name: 'thumbs', created_at: '2026-11-01T00:00:00Z' },
        ]),
      'PUT /buckets/photos/lifecycle': (call) => json(200, bodyOf(call)),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('button', { name: 'Delete after 30 days' }));
    fireEvent.click(within(form()).getByRole('button', { name: 'Remove old versions after 90 days' }));
    fireEvent.click(within(form()).getByRole('button', { name: 'Abort uploads after 7 days' }));
    expect((within(form()).getByLabelText('Days after an object is written') as HTMLInputElement).value).toBe('30');
    expect((within(form()).getByLabelText('Remove old versions after (days)') as HTMLInputElement).value).toBe('90');
    expect((within(form()).getByLabelText('Abort unfinished uploads after (days)') as HTMLInputElement).value).toBe('7');

    fireEvent.click(within(form()).getByRole('radio', { name: 'A sub-bucket' }));
    const picker = await within(form()).findByRole('combobox', { name: 'Sub-bucket' });
    expect(within(picker).getAllByRole('option').map((option) => option.textContent)).toEqual([
      'Choose a sub-bucket',
      'raw',
      'thumbs',
    ]);
    fireEvent.change(picker, { target: { value: 'thumbs' } });
    expect(form().textContent).toContain('Objects in thumbs/ are deleted 30 days after they are written');
    expectEveryButtonHasATitle();
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    await screen.findByText(LIFECYCLE_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/lifecycle')[0])).toEqual({
      rules: [{ enabled: true, prefix: 'thumbs/', expiration_days: 30, noncurrent_days: 90, abort_incomplete_days: 7 }],
    });
  });

  it('lets a sub-bucket be typed, narrows the list by it, and reaches more with Load more', async () => {
    const api = signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [] }),
      'GET /buckets/photos/subbucket-pages': (call) => {
        if (call.query.get('prefix') === 'item-0') {
          return subBucketPage([{ name: 'item-0042', created_at: '2026-11-01T00:00:00Z' }]);
        }
        if (call.query.get('start_after') === 'b') {
          return subBucketPage([{ name: 'c', created_at: '2026-11-01T00:00:00Z' }]);
        }
        return json(200, {
          items: [
            { name: 'a', created_at: '2026-11-01T00:00:00Z' },
            { name: 'b', created_at: '2026-11-01T00:00:00Z' },
          ],
          next_start_after: 'b',
        });
      },
      'PUT /buckets/photos/lifecycle': (call) => json(200, bodyOf(call)),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('radio', { name: 'A sub-bucket' }));
    const options = () =>
      within(within(form()).getByRole('combobox', { name: 'Sub-bucket' }))
        .getAllByRole('option')
        .map((option) => option.textContent);
    await waitFor(() => {
      expect(options()).toEqual(['Choose a sub-bucket', 'a', 'b']);
    });
    fireEvent.click(within(form()).getByRole('button', { name: 'Load more' }));
    await waitFor(() => {
      expect(options()).toEqual(['Choose a sub-bucket', 'a', 'b', 'c']);
    });
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')[1]?.query.get('start_after')).toBe('b');

    typeIn('Sub-bucket name', 'item-0');
    await waitFor(() => {
      expect(options()).toEqual(['Choose a sub-bucket', 'item-0042']);
    });
    typeIn('Sub-bucket name', 'item-0099');
    fireEvent.click(within(form()).getByRole('button', { name: 'Abort uploads after 7 days' }));
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    await screen.findByText(LIFECYCLE_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/lifecycle')[0])).toEqual({
      rules: [{ enabled: true, prefix: 'item-0099/', abort_incomplete_days: 7 }],
    });
  });

  it('says what is missing before anything is sent', async () => {
    const api = signedIn({ 'GET /buckets/photos/lifecycle': () => json(200, { rules: [] }) });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    const save = () => {
      fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    };
    save();
    expect((await within(form()).findByRole('alert')).textContent).toContain(NOTHING_TO_DO);

    typeIn('Abort unfinished uploads after (days)', '0');
    save();
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain(DAYS_RULE);
    });
    typeIn('Abort unfinished uploads after (days)', '100001');
    save();
    expect(within(form()).getByRole('alert').textContent).toContain(DAYS_RULE);

    typeIn('Abort unfinished uploads after (days)', '');
    fireEvent.click(within(form()).getByRole('radio', { name: 'After a number of days' }));
    typeIn('Days after an object is written', '5');
    fireEvent.click(within(form()).getByRole('checkbox', { name: 'Clean up delete markers that are the only version left' }));
    save();
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain(DELETE_OR_MARKERS);
    });

    fireEvent.click(within(form()).getByRole('radio', { name: 'A folder' }));
    save();
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain('Type the folder the rule is for');
    });
    // The hint says what a prefix without a slash means.
    typeIn('Folder', 'photos');
    expect(form().textContent).toContain('Without a slash at the end this is every key beginning with photos');
    expect(api.callsTo('PUT', '/buckets/photos/lifecycle')).toHaveLength(0);
  });

  it('shows what the API says when it refuses the rules, and keeps the form as typed', async () => {
    signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [] }),
      'PUT /buckets/photos/lifecycle': () =>
        refusedWith(400, 'InvalidArgument', 'Invalid argument', 'rule 0: an expiration date is midnight UTC'),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('radio', { name: 'On a date' }));
    typeIn('Day (from midnight UTC)', '2027-03-01');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain('The rules were refused: bucket photos keeps the rules it had.');
    expect(alert.textContent).toContain('rule 0: an expiration date is midnight UTC');
    expect((within(form()).getByLabelText('Day (from midnight UTC)') as HTMLInputElement).value).toBe('2027-03-01');
  });

  it('edits a rule in its place in the list', async () => {
    const api = signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [PHOTOS, LOGS] }),
      'PUT /buckets/photos/lifecycle': (call) => json(200, bodyOf(call)),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Lifecycle rules of bucket photos' });
    fireEvent.click(within(rowOf('photos')).getByRole('button', { name: 'Edit photos' }));
    expect((within(form()).getByLabelText('Folder') as HTMLInputElement).value).toBe('photos/');
    typeIn('Remove old versions after (days)', '');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));

    await screen.findByText(LIFECYCLE_SAVED);
    const withoutVersions: LifecycleRule = { ...PHOTOS };
    delete withoutVersions.noncurrent_days;
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/lifecycle')[0])).toEqual({ rules: [withoutVersions, LOGS] });
  });

  it('turns a rule on and off with its switch, sending the whole list', async () => {
    const api = signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [PHOTOS, LOGS] }),
      'PUT /buckets/photos/lifecycle': (call) => json(200, bodyOf(call)),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Lifecycle rules of bucket photos' });
    fireEvent.click(within(rowOf('logs')).getByRole('switch', { name: 'logs is on' }));

    expect(await screen.findByText('Turned logs on.')).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/lifecycle');
    expectSentAsAChange(put);
    expect(bodyOf(put)).toEqual({ rules: [PHOTOS, { ...LOGS, enabled: true }] });
    expect((within(rowOf('logs')).getByRole('switch', { name: 'logs is on' }) as HTMLInputElement).checked).toBe(true);
  });

  it('removes a rule by sending the others, and the last one by removing the rules', async () => {
    const api = signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [PHOTOS, LOGS] }),
      'PUT /buckets/photos/lifecycle': (call) => json(200, bodyOf(call)),
      'DELETE /buckets/photos/lifecycle': () => noContent(),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Lifecycle rules of bucket photos' });
    fireEvent.click(within(rowOf('logs')).getByRole('button', { name: 'Remove' }));
    fireEvent.click(within(rowOf('logs')).getByRole('button', { name: 'Yes, remove' }));
    expect(await screen.findByText('Removed logs.')).toBeDefined();
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/lifecycle')[0])).toEqual({ rules: [PHOTOS] });

    fireEvent.click(within(rowOf('photos')).getByRole('button', { name: 'Remove' }));
    expect(within(rowOf('photos')).getByRole('group', { name: 'Remove photos, the last lifecycle rule of bucket photos?' })).toBeDefined();
    fireEvent.click(within(rowOf('photos')).getByRole('button', { name: 'Yes, remove' }));
    expect(await screen.findByText(/Removed photos, the last lifecycle rule of bucket photos/)).toBeDefined();
    const deletes = api.callsTo('DELETE', '/buckets/photos/lifecycle');
    expect(deletes).toHaveLength(1);
    expectSentAsAChange(deletes[0]);
    // No PUT with an empty list: the contract asks for 1 to 1000 rules.
    expect(api.callsTo('PUT', '/buckets/photos/lifecycle')).toHaveLength(1);
    expect(screen.getByText(/This bucket has no lifecycle rules/)).toBeDefined();
  });

  it('becomes read-only once the API refuses a change with 403', async () => {
    signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [PHOTOS] }),
      'PUT /buckets/photos/lifecycle': DENIED,
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Lifecycle rules of bucket photos' });
    fireEvent.click(within(rowOf('photos')).getByRole('switch', { name: 'photos is on' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('You may not change the lifecycle rules of bucket photos.');
    expect(screen.getByText(/they are shown, not offered for change/)).toBeDefined();
    // The rule is still shown, as the API keeps it, with nothing to change it with.
    expect(rowOf('photos').textContent).toContain(sentenceOf(PHOTOS));
    expect(rowOf('photos').textContent).toContain('On');
    expect(screen.queryByRole('switch')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit photos' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Remove' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add rule' })).toBeNull();
  });

  it('stays changeable when a 403 is for the CSRF token', async () => {
    signedIn({
      'GET /buckets/photos/lifecycle': () => json(200, { rules: [PHOTOS] }),
      'PUT /buckets/photos/lifecycle': () => refusal(403, 'CSRFTokenInvalid', 'CSRF token invalid'),
    });
    render(<LifecycleSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Lifecycle rules of bucket photos' });
    fireEvent.click(within(rowOf('photos')).getByRole('switch', { name: 'photos is on' }));
    await screen.findByRole('alert');
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDefined();
    expect(screen.queryByText(/they are shown, not offered for change/)).toBeNull();
  });
});
