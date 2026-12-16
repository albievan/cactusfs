import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import type { TransformRule, TransformStatus } from '../api/client';
import { CSRF_TOKEN, json, noContent, refusal, signedIn, type Call, type Handler } from '../test/fakeApi';
import { exampleOf, ownerOf, skipReasonOf, transformSentenceOf } from '../ui/transforms';
import {
  ALBIES_EXAMPLE,
  ignoredTargetWords,
  ITEM_LENGTH_RULE,
  SEQUENCE_LENGTH_RULE,
  SUB_BUCKET_CHOICE_NEEDS_LEVEL_12,
  SUB_BUCKET_LEVEL_NOT_KNOWN,
  TRANSFORMS_SAVED,
  TransformationsSection,
} from './Transformations';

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

const ALBIE_ID = 'a'.repeat(32);
const SCANS_ID = 'b'.repeat(32);

/** Albie's example: 0231231.jpg into catalogue/023123/<GUID>.jpg. */
const ALBIE: TransformRule = {
  id: ALBIE_ID,
  label: 'items',
  enabled: true,
  pattern: { item_length: 6, item_class: 'digits', sequence_length: 1, extension: 'required' },
  target_bucket: 'catalogue',
};

const SCANS: TransformRule = {
  id: SCANS_ID,
  enabled: false,
  prefix: 'scans/',
  pattern: { item_length: 4, item_class: 'alnum', sequence_length: 0, extension: 'optional' },
  target_bucket: 'archive',
};

const SET_AT = '2026-12-14T09:00:00Z';
const OWNER = { user: 'alice', via: 'console' };

const STATUS: TransformStatus = {
  state: 'ok',
  pending: 3,
  oldest_pending_at: '2026-12-14T10:00:00Z',
  copied: 1200,
  already: 4,
  failed: 2,
  lost: 0,
  skipped: [
    { reason: 'no_match', count: 17 },
    { reason: 'sse_c', count: 1 },
  ],
  last_success_at: '2026-12-14T10:05:00Z',
};

const ALBIE_SENTENCE =
  'Files like 0231231.jpg in this bucket are copied to catalogue/023123/<GUID>.jpg - the first 6 digits name the sub-bucket (made when missing), the last digit is kept as metadata.';

/**
 * A signed-in node with the rules given, its buckets listed and the status
 * of its transformations, and whatever else a test adds.
 */
function node(rules: TransformRule[], more: Record<string, Handler> = {}) {
  return signedIn({
    'GET /buckets/photos/transformations': () =>
      json(200, rules.length === 0 ? { rules } : { rules, owner: OWNER, set_at: SET_AT }),
    'GET /buckets/photos/transformations/status': () => json(200, STATUS),
    'GET /buckets': () =>
      json(200, [
        { name: 'archive', created_at: SET_AT },
        { name: 'catalogue', created_at: SET_AT },
        { name: 'photos', created_at: SET_AT },
      ]),
    ...more,
  });
}

/** What a PUT answers: the rules as sent, the new ones given IDs, the caller their owner. */
function kept(call: Call): Response {
  const sent = bodyOf(call) as { rules: TransformRule[] };
  return json(200, {
    rules: sent.rules.map((rule, index) => ({ ...rule, id: rule.id ?? String(index).padStart(32, 'c') })),
    owner: { user: 'bob', via: 'console' },
    set_at: SET_AT,
  });
}

function unfold() {
  fireEvent.click(screen.getByRole('button', { name: 'Transformations' }));
}

/**
 * The sub-buckets of the target buckets, by bucket and then by the path of
 * the one they are in ("" for the bucket), answered as
 * `GET /buckets/{bucket}/subbucket-pages` answers: by `parent`, with a
 * `prefix` - which finds one by its name - and at most `limit`.
 */
const TARGET_TREES: Record<string, Record<string, string[]>> = {
  catalogue: { '': ['a', 'm'], a: ['b'], 'a/b': [], m: [] },
  archive: { '': ['old'], old: [] },
};

function subBucketPages(bucket: string): Handler {
  return (call) => {
    const parent = call.query.get('parent') ?? '';
    const prefix = call.query.get('prefix') ?? '';
    const limit = Number(call.query.get('limit') ?? '1000');
    const names = (TARGET_TREES[bucket]?.[parent] ?? []).filter((name) => name.startsWith(prefix)).slice(0, limit);
    return json(200, {
      items: names.map((name) => ({ name, path: parent === '' ? name : `${parent}/${name}`, created_at: SET_AT })),
    });
  };
}

/** The answers the tree of a target bucket reads: the pages of its sub-buckets, and the deployment's depth. */
const TREE_ROUTES: Record<string, Handler> = {
  'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
  'GET /buckets/catalogue/subbucket-pages': subBucketPages('catalogue'),
  'GET /buckets/archive/subbucket-pages': subBucketPages('archive'),
};

/** The tree of sub-buckets of the target bucket in the form. */
function targetTree(bucket: string): HTMLElement {
  return within(form()).getByRole('tree', { name: `Target sub-bucket in bucket ${bucket}` });
}

/** Clicks a node of the tree of the target bucket by its row: it chooses it. */
function chooseInTree(bucket: string, name: string) {
  const row = within(targetTree(bucket)).getByRole('treeitem', { name }).querySelector(':scope > .sbt-row');
  if (row === null) {
    throw new Error(`no row for ${name}`);
  }
  fireEvent.click(row);
}

/** The breadcrumb under the tree: where the copies go. */
function whereTheCopiesGo(): string {
  return within(form()).getByRole('navigation', { name: 'Where the copies go' }).textContent;
}

function list() {
  return screen.getByRole('list', { name: 'Name transformations of bucket photos' });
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
  return screen.getByRole('form', { name: /name transformation$/ });
}

function typeIn(label: string, value: string) {
  fireEvent.change(within(form()).getByLabelText(label), { target: { value } });
}

describe('the sentence of a name transformation', () => {
  it.each<[string, TransformRule, string]>([
    ["Albie's example", ALBIE, ALBIE_SENTENCE],
    [
      'letters and digits, an optional extension, in a folder',
      SCANS,
      'Files like a1b2.jpg (or a1b2, without an extension) in scans/ are copied to archive/a1b2/<GUID>.jpg - the first 4 letters and digits, lower-cased, name the sub-bucket (made when missing).',
    ],
    [
      'no extension, a longer sequence, a prefix that is not a folder',
      {
        enabled: true,
        prefix: 'in',
        pattern: { item_length: 1, item_class: 'digits', sequence_length: 3, extension: 'none' },
        target_bucket: 'photos',
      },
      'Files like 0123 (without an extension) under keys beginning with in are copied to photos/0/<GUID> - the first digit names the sub-bucket (made when missing), the last 3 digits are kept as metadata.',
    ],
    [
      'a target not chosen yet',
      { ...ALBIE, target_bucket: '' },
      'Files like 0231231.jpg in this bucket are copied to a target bucket not chosen yet/023123/<GUID>.jpg - the first 6 digits name the sub-bucket (made when missing), the last digit is kept as metadata.',
    ],
  ])('says %s', (_, rule, sentence) => {
    expect(transformSentenceOf(rule)).toBe(sentence);
  });

  it('puts the copies under the target sub-bucket, when the rule has one', () => {
    expect(transformSentenceOf({ ...ALBIE, target_sub_bucket: 'a/b' })).toBe(
      'Files like 0231231.jpg in this bucket are copied to catalogue/a/b/023123/<GUID>.jpg - the first 6 digits name the sub-bucket (made when missing), the last digit is kept as metadata.',
    );
    expect(transformSentenceOf({ ...ALBIE, target_sub_bucket: '' })).toBe(ALBIE_SENTENCE);
  });

  it('makes example names of every length the contract allows', () => {
    for (let length = 1; length <= 63; length++) {
      for (const itemClass of ['digits', 'alnum'] as const) {
        const example = exampleOf({ item_length: length, item_class: itemClass, sequence_length: 9, extension: 'none' });
        expect(example.item).toHaveLength(length);
        expect(example.item).toMatch(itemClass === 'digits' ? /^\d+$/ : /^[a-z0-9]+$/);
        expect(example.name).toBe(`${example.item}123456789`);
      }
    }
  });

  it('names the owner and the reasons in words, and an unknown one as it is', () => {
    expect(ownerOf({ user: 'alice', via: 'console' })).toBe('alice');
    expect(ownerOf({ user: 'bob', access_key_id: 'AKBOB', via: 'api-key' })).toBe('bob, with API key AKBOB');
    expect(ownerOf({ access_key_id: 'ROOTKEY', via: 'root' })).toBe('the root key ROOTKEY');
    expect(skipReasonOf('no_target_bucket')).toBe('the target bucket is not there');
    expect(skipReasonOf('gave_up')).toBe('copies kept failing for a day and were given up - Run now copies them');
    expect(skipReasonOf('source_gone')).toBe('the object was replaced or deleted before it was copied');
    expect(skipReasonOf('no_target_sub_bucket')).toBe(
      'the target sub-bucket is not there any more - it is never made again; change the rule',
    );
    expect(skipReasonOf('sub_bucket_too_deep')).toBe("the item's sub-bucket would be deeper than the deployment allows");
    expect(skipReasonOf('toString')).toBe('toString');
    expect(skipReasonOf('brand_new')).toBe('brand_new');
  });
});

describe('the name transformations of a bucket', () => {
  it('are folded until asked for, then shown a sentence each, with the owner, a switch, Edit and Remove', async () => {
    const api = node([ALBIE, SCANS]);
    render(<TransformationsSection bucket="photos" />);
    expect(api.callsTo('GET', '/buckets/photos/transformations')).toHaveLength(0);

    unfold();
    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    expect(within(list()).getAllByRole('listitem')).toHaveLength(2);
    expect(rowOf('items').textContent).toContain(ALBIE_SENTENCE);
    expect(rowOf('Rule 2').textContent).toContain('in scans/ are copied to archive/a1b2/<GUID>.jpg');
    expect((within(rowOf('items')).getByRole('switch', { name: 'items is on' }) as HTMLInputElement).checked).toBe(true);
    expect((within(rowOf('Rule 2')).getByRole('switch', { name: 'Rule 2 is on' }) as HTMLInputElement).checked).toBe(false);
    expect(within(rowOf('items')).getByRole('button', { name: 'Edit items' })).toBeDefined();
    expect(within(rowOf('items')).getByRole('button', { name: 'Remove' })).toBeDefined();
    expect(screen.getByText(/Copies are made as alice, who set the rules/).textContent).toContain(
      'They stop if that access goes',
    );
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDefined();
    await screen.findByText(/^Working\./);
    expect(screen.queryByRole('alert')).toBeNull();
    expectEveryButtonHasATitle();
  });

  it('says that a bucket has none, and offers no try, status or run', async () => {
    const api = node([]);
    render(<TransformationsSection bucket="photos" />);
    unfold();

    expect(await screen.findByText(/This bucket has no name transformations/)).toBeDefined();
    expect(screen.queryByText(/Copies are made as/)).toBeNull();
    expect(screen.queryByRole('form', { name: 'Try a name' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Run now' })).toBeNull();
    expect(api.callsTo('GET', '/buckets/photos/transformations/status')).toHaveLength(0);
  });

  it('says in a line, without an alert, that the caller may not see them', async () => {
    signedIn({ 'GET /buckets/photos/transformations': DENIED });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    expect(await screen.findByText('You may not see the name transformations of this bucket.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add rule' })).toBeNull();
  });

  it('adds a rule built from parts, sending the whole list with its pattern as a change', async () => {
    const api = node([SCANS], { 'PUT /buckets/photos/transformations': kept });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    typeIn('Label (optional)', 'items');
    fireEvent.click(within(form()).getByRole('button', { name: ALBIES_EXAMPLE }));
    expect((within(form()).getByLabelText('Item: characters') as HTMLInputElement).value).toBe('6');
    expect((within(form()).getByLabelText('Then a sequence of digits') as HTMLInputElement).value).toBe('1');
    const target = await within(form()).findByRole('combobox', { name: 'Target bucket' });
    expect(within(target).getAllByRole('option').map((option) => option.textContent)).toEqual([
      'Choose a bucket',
      'archive',
      'catalogue',
      'photos',
    ]);
    fireEvent.change(target, { target: { value: 'catalogue' } });
    // The sentence of the rule is shown as it is built.
    expect(form().textContent).toContain(ALBIE_SENTENCE);
    expectEveryButtonHasATitle();
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    expect(await screen.findByText(TRANSFORMS_SAVED)).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/transformations');
    expectSentAsAChange(put);
    const withoutId: TransformRule = { ...ALBIE };
    delete withoutId.id;
    expect(bodyOf(put)).toEqual({ rules: [SCANS, withoutId] });
    expect(screen.queryByRole('form', { name: 'New name transformation' })).toBeNull();
    expect(rowOf('items').textContent).toContain(ALBIE_SENTENCE);
    // The answer's owner is shown: who saved the rules.
    expect(screen.getByText(/Copies are made as bob/)).toBeDefined();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Add rule' }));
  });

  it('builds a rule of letters and digits in a folder, without an extension', async () => {
    const api = node([], { 'PUT /buckets/photos/transformations': kept });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('radio', { name: 'A folder' }));
    typeIn('Folder', 'incoming/');
    typeIn('Item: characters', '3');
    fireEvent.change(within(form()).getByRole('combobox', { name: 'Item: made of' }), { target: { value: 'alnum' } });
    typeIn('Then a sequence of digits', '0');
    fireEvent.change(within(form()).getByRole('combobox', { name: 'Extension' }), { target: { value: 'none' } });
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), { target: { value: 'photos' } });
    expect(form().textContent).toContain(
      'Files like a1b (without an extension) in incoming/ are copied to photos/a1b/<GUID> - the first 3 letters and digits, lower-cased, name the sub-bucket (made when missing).',
    );
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0])).toEqual({
      rules: [
        {
          enabled: true,
          prefix: 'incoming/',
          pattern: { item_length: 3, item_class: 'alnum', sequence_length: 0, extension: 'none' },
          target_bucket: 'photos',
        },
      ],
    });
  });

  it('says what is missing before anything is sent', async () => {
    const api = node([]);
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    const save = () => {
      fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    };
    save();
    expect((await within(form()).findByRole('alert')).textContent).toContain('Choose the bucket the copies go to.');

    typeIn('Item: characters', '64');
    expect(form().textContent).toContain(ITEM_LENGTH_RULE);
    save();
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain(ITEM_LENGTH_RULE);
    });
    typeIn('Item: characters', '6');
    typeIn('Then a sequence of digits', '10');
    save();
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain(SEQUENCE_LENGTH_RULE);
    });
    typeIn('Then a sequence of digits', '1');
    fireEvent.click(within(form()).getByRole('radio', { name: 'A folder' }));
    save();
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain('Type the folder the rule is for');
    });
    expect(api.callsTo('PUT', '/buckets/photos/transformations')).toHaveLength(0);
  });

  it('shows the sub-buckets of the target bucket as a tree once one is chosen, and sends the one chosen', async () => {
    const api = node([], { 'PUT /buckets/photos/transformations': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('button', { name: ALBIES_EXAMPLE }));
    const target = await within(form()).findByRole('combobox', { name: 'Target bucket' });
    // No tree before there is a bucket.
    expect(within(form()).queryByRole('tree')).toBeNull();
    fireEvent.change(target, { target: { value: 'catalogue' } });

    // The bucket, closed, and chosen: the copies go into the bucket itself.
    const root = within(targetTree('catalogue')).getByRole('treeitem', { name: 'catalogue' });
    expect(root.getAttribute('aria-expanded')).toBe('false');
    expect(root.getAttribute('aria-selected')).toBe('true');
    expect(whereTheCopiesGo()).toBe('catalogue › <item>/<GUID>.<ext>');
    chooseInTree('catalogue', 'catalogue');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'a' });
    chooseInTree('catalogue', 'a');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'b' });
    chooseInTree('catalogue', 'b');
    expect(whereTheCopiesGo()).toBe('catalogue › a › b › <item>/<GUID>.<ext>');
    // The sentence says where, as it is built.
    expect(form().textContent).toContain('are copied to catalogue/a/b/023123/<GUID>.jpg');
    // Only sub-buckets were read, never an object of the target.
    await waitFor(() => {
      expect(within(targetTree('catalogue')).getByRole('treeitem', { name: 'b' }).hasAttribute('aria-expanded')).toBe(
        false,
      );
    });
    expect(api.calls.filter((call) => call.path.startsWith('/buckets/catalogue')).map((call) => call.path)).toEqual(
      Array(3).fill('/buckets/catalogue/subbucket-pages'),
    );

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const [put] = api.callsTo('PUT', '/buckets/photos/transformations');
    expectSentAsAChange(put);
    const sent = (bodyOf(put) as { rules: TransformRule[] }).rules[0];
    expect(sent?.target_bucket).toBe('catalogue');
    expect(sent?.target_sub_bucket).toBe('a/b');
    expect(rowOf('Rule 1').textContent).toContain('catalogue/a/b/023123/<GUID>.jpg');
  });

  it('goes back to the bucket itself when another bucket is chosen, and sends no target sub-bucket for it', async () => {
    const api = node([], { 'PUT /buckets/photos/transformations': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    const target = await within(form()).findByRole('combobox', { name: 'Target bucket' });
    fireEvent.change(target, { target: { value: 'catalogue' } });
    chooseInTree('catalogue', 'catalogue');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'm' });
    chooseInTree('catalogue', 'm');
    expect(whereTheCopiesGo()).toBe('catalogue › m › <item>/<GUID>.<ext>');

    fireEvent.change(target, { target: { value: 'archive' } });
    const root = within(targetTree('archive')).getByRole('treeitem', { name: 'archive' });
    expect(root.getAttribute('aria-selected')).toBe('true');
    expect(root.getAttribute('aria-expanded')).toBe('false');
    expect(whereTheCopiesGo()).toBe('archive › <item>/<GUID>.<ext>');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const sent = (bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0]) as { rules: TransformRule[] }).rules[0];
    expect(sent?.target_bucket).toBe('archive');
    expect(sent !== undefined && 'target_sub_bucket' in sent).toBe(false);
  });

  it("shows a rule's saved target sub-bucket opened and chosen in the tree when it is edited, and keeps it", async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    const api = node([saved], { 'PUT /buckets/photos/transformations': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    expect(rowOf('items').textContent).toContain('catalogue/a/b/023123/<GUID>.jpg');
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    const b = await within(targetTree('catalogue')).findByRole('treeitem', { name: 'b' });
    expect(b.getAttribute('aria-selected')).toBe('true');
    expect(b.getAttribute('aria-level')).toBe('3');
    for (const name of ['catalogue', 'a']) {
      expect(within(targetTree('catalogue')).getByRole('treeitem', { name }).getAttribute('aria-expanded')).toBe('true');
    }
    expect(whereTheCopiesGo()).toBe('catalogue › a › b › <item>/<GUID>.<ext>');
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/catalogue/subbucket-pages').map((call) => call.query.get('parent'))).toEqual([
        null,
        'a',
        'a/b',
      ]);
    });

    typeIn('Item: characters', '5');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0])).toEqual({
      rules: [{ ...saved, pattern: { ...ALBIE.pattern, item_length: 5 } }],
    });
  });

  it('sends no target sub-bucket once the bucket itself is chosen for a rule saved with one', async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    const api = node([saved], { 'PUT /buckets/photos/transformations': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'b' });
    chooseInTree('catalogue', 'catalogue');
    expect(within(targetTree('catalogue')).getByRole('treeitem', { name: 'catalogue' }).getAttribute('aria-selected')).toBe(
      'true',
    );
    expect(whereTheCopiesGo()).toBe('catalogue › <item>/<GUID>.<ext>');
    expect(form().textContent).toContain('are copied to catalogue/023123/<GUID>.jpg');
    // The depth was read once for the form.
    expect(api.callsTo('GET', '/settings/sub-buckets')).toHaveLength(1);

    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const sent = (bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0]) as { rules: TransformRule[] }).rules[0];
    expect(sent).toEqual(ALBIE);
    expect(sent !== undefined && 'target_sub_bucket' in sent).toBe(false);
  });

  it('reads the depth once for the form, not again for each bucket chosen', async () => {
    const api = node([], TREE_ROUTES);
    render(<TransformationsSection bucket="photos" />);
    unfold();
    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    const target = await within(form()).findByRole('combobox', { name: 'Target bucket' });
    fireEvent.change(target, { target: { value: 'catalogue' } });
    fireEvent.change(target, { target: { value: 'archive' } });
    fireEvent.change(target, { target: { value: 'catalogue' } });
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/sub-buckets')).toHaveLength(1);
    });
    expect(api.calls.filter((call) => call.path.endsWith('/subbucket-pages'))).toHaveLength(0);
  });

  it('edits a rule in its place, keeping its ID', async () => {
    const api = node([ALBIE, SCANS], { 'PUT /buckets/photos/transformations': kept });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    expect((within(form()).getByLabelText('Item: characters') as HTMLInputElement).value).toBe('6');
    typeIn('Item: characters', '5');
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));

    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0])).toEqual({
      rules: [{ ...ALBIE, pattern: { ...ALBIE.pattern, item_length: 5 } }, SCANS],
    });
  });

  it('turns a rule on with its switch, sending the whole list', async () => {
    const api = node([ALBIE, SCANS], { 'PUT /buckets/photos/transformations': kept });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('Rule 2')).getByRole('switch', { name: 'Rule 2 is on' }));

    expect(await screen.findByText('Turned Rule 2 on.')).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/transformations');
    expectSentAsAChange(put);
    expect(bodyOf(put)).toEqual({ rules: [ALBIE, { ...SCANS, enabled: true }] });
  });

  it('removes a rule by sending the others, and the last one by removing the rules', async () => {
    const api = node([ALBIE, SCANS], {
      'PUT /buckets/photos/transformations': kept,
      'DELETE /buckets/photos/transformations': () => noContent(),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('Rule 2')).getByRole('button', { name: 'Remove' }));
    fireEvent.click(within(rowOf('Rule 2')).getByRole('button', { name: 'Yes, remove' }));
    expect(await screen.findByText('Removed Rule 2.')).toBeDefined();
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0])).toEqual({ rules: [ALBIE] });

    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Remove' }));
    expect(
      within(rowOf('items')).getByRole('group', { name: 'Remove items, the last name transformation of bucket photos?' }),
    ).toBeDefined();
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Yes, remove' }));
    expect(await screen.findByText(/Removed items, the last name transformation of bucket photos/)).toBeDefined();
    const deletes = api.callsTo('DELETE', '/buckets/photos/transformations');
    expect(deletes).toHaveLength(1);
    expectSentAsAChange(deletes[0]);
    // No PUT with an empty list: the contract asks for 1 to 100 rules.
    expect(api.callsTo('PUT', '/buckets/photos/transformations')).toHaveLength(1);
    expect(screen.getByText(/This bucket has no name transformations/)).toBeDefined();
    expect(screen.queryByText(/Copies are made as/)).toBeNull();
  });

  it('shows the detail of a rule the API refuses, and keeps the form as typed', async () => {
    node([], {
      'PUT /buckets/photos/transformations': () =>
        refusedWith(400, 'InvalidArgument', 'Invalid argument', 'rule 0: target bucket "catalogue" does not exist'),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    typeIn('Item: characters', '7');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain('The rules were refused: bucket photos keeps the rules it had.');
    expect(alert.textContent).toContain('rule 0: target bucket "catalogue" does not exist');
    expect((within(form()).getByLabelText('Item: characters') as HTMLInputElement).value).toBe('7');
  });

  it('becomes read-only once the API refuses a change with 403', async () => {
    node([ALBIE], { 'PUT /buckets/photos/transformations': DENIED });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('items')).getByRole('switch', { name: 'items is on' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('You may not change the name transformations of bucket photos');
    expect(screen.getByText(/they are shown, not offered for change/)).toBeDefined();
    expect(rowOf('items').textContent).toContain(ALBIE_SENTENCE);
    expect(screen.queryByRole('switch')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit items' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Remove' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add rule' })).toBeNull();
  });

  it('keeps the form, not read-only, when a rule saved from it is refused with 403, so that its target can be changed', async () => {
    const api = node([], {
      'PUT /buckets/photos/transformations': (call) =>
        (bodyOf(call) as { rules: TransformRule[] }).rules[0]?.target_bucket === 'archive' ? DENIED() : kept(call),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    const target = await within(form()).findByRole('combobox', { name: 'Target bucket' });
    fireEvent.change(target, { target: { value: 'archive' } });
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain('may not write to a target bucket of them');
    expect(screen.queryByText(/they are shown, not offered for change/)).toBeNull();

    fireEvent.change(within(form()).getByRole('combobox', { name: 'Target bucket' }), { target: { value: 'catalogue' } });
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    expect(await screen.findByText(TRANSFORMS_SAVED)).toBeDefined();
    expect(api.callsTo('PUT', '/buckets/photos/transformations')).toHaveLength(2);
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDefined();
  });

  it('stays changeable when a 403 is for the CSRF token', async () => {
    node([ALBIE], {
      'PUT /buckets/photos/transformations': () => refusal(403, 'CSRFTokenInvalid', 'CSRF token invalid'),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('items')).getByRole('switch', { name: 'items is on' }));
    await screen.findByRole('alert');
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDefined();
    expect(screen.queryByText(/they are shown, not offered for change/)).toBeNull();
  });
});

/**
 * What a node of 0.9.0 (metadata level 11) answers a PUT: it does not know
 * `target_sub_bucket`, keeps each rule without it - into the target bucket
 * itself - and answers 200.
 */
function keptByAnOlderNode(call: Call): Response {
  const sent = bodyOf(call) as { rules: TransformRule[] };
  return json(200, {
    rules: sent.rules.map((rule, index) => {
      const { target_sub_bucket: ignored, ...rest } = rule;
      void ignored;
      return { ...rest, id: rule.id ?? String(index).padStart(32, 'c') };
    }),
    owner: { user: 'bob', via: 'console' },
    set_at: SET_AT,
  });
}

/** The answers of the tree of catalogue, with the deployment's depth answered as given. */
function treeRoutesWithDepth(depth: Handler): Record<string, Handler> {
  return { ...TREE_ROUTES, 'GET /settings/sub-buckets': depth };
}

describe('a target sub-bucket while a node below metadata level 12 remains', () => {
  it.each([
    ['503 below metadata level 12', () => refusal(503, 'Unavailable', 'Unavailable')],
    ['404 NotFound from a node of an older release', () => refusal(404, 'NotFound', 'Not found')],
  ])('offers no sub-bucket when the depth is answered %s, and saves into the bucket itself', async (_, depth) => {
    const api = node([], { 'PUT /buckets/photos/transformations': kept, ...treeRoutesWithDepth(depth) });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    expect(await within(form()).findByText(SUB_BUCKET_CHOICE_NEEDS_LEVEL_12)).toBeDefined();
    expect(within(form()).queryByRole('tree')).toBeNull();
    expect(within(form()).queryByRole('button', { name: 'Into the bucket itself' })).toBeNull();
    expect(form().textContent).toContain('are copied to catalogue/023123/<GUID>.jpg');
    expect(api.calls.filter((call) => call.path.endsWith('/subbucket-pages'))).toHaveLength(0);
    expectEveryButtonHasATitle();

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const sent = (bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0]) as { rules: TransformRule[] }).rules[0];
    expect(sent?.target_bucket).toBe('catalogue');
    expect(sent !== undefined && 'target_sub_bucket' in sent).toBe(false);
  });

  it('still shows the sub-bucket of a rule saved with one, keeps it, or moves it into the bucket itself', async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    const api = node([saved], {
      'PUT /buckets/photos/transformations': kept,
      ...treeRoutesWithDepth(() => refusal(503, 'Unavailable', 'Unavailable')),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    expect(rowOf('items').textContent).toContain('catalogue/a/b/023123/<GUID>.jpg');
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    expect(await within(form()).findByText(SUB_BUCKET_CHOICE_NEEDS_LEVEL_12)).toBeDefined();
    expect(within(form()).getByText(/copies into sub-bucket a\/b of catalogue/)).toBeDefined();
    expect(form().textContent).toContain('are copied to catalogue/a/b/023123/<GUID>.jpg');

    fireEvent.click(within(form()).getByRole('button', { name: 'Into the bucket itself' }));
    expect(within(form()).queryByText(/copies into sub-bucket a\/b/)).toBeNull();
    expect(form().textContent).toContain('are copied to catalogue/023123/<GUID>.jpg');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0])).toEqual({ rules: [ALBIE] });
  });

  it('asks for the depth again with Try again, and offers the tree once it is answered', async () => {
    let answered = false;
    const api = node([], {
      ...treeRoutesWithDepth(() => (answered ? json(200, { max_depth: 15 }) : refusal(503, 'Unavailable', 'Unavailable'))),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    await within(form()).findByText(SUB_BUCKET_CHOICE_NEEDS_LEVEL_12);
    answered = true;
    fireEvent.click(within(form()).getByRole('button', { name: 'Try again' }));
    expect(await within(form()).findByRole('tree', { name: 'Target sub-bucket in bucket catalogue' })).toBeDefined();
    expect(within(form()).queryByText(SUB_BUCKET_CHOICE_NEEDS_LEVEL_12)).toBeNull();
    expect(api.callsTo('GET', '/settings/sub-buckets')).toHaveLength(2);
  });

  it('offers the tree to a caller who may not read the depth (403), saying the level cannot be told', async () => {
    const api = node([], { 'PUT /buckets/photos/transformations': kept, ...treeRoutesWithDepth(DENIED) });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    expect(await within(form()).findByText(SUB_BUCKET_LEVEL_NOT_KNOWN)).toBeDefined();
    chooseInTree('catalogue', 'catalogue');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'a' });
    chooseInTree('catalogue', 'a');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const sent = (bodyOf(api.callsTo('PUT', '/buckets/photos/transformations')[0]) as { rules: TransformRule[] }).rules[0];
    expect(sent?.target_sub_bucket).toBe('a');
  });

  it('says so when an older node saved a new rule without its target sub-bucket, and shows what was kept', async () => {
    const api = node([], { 'PUT /buckets/photos/transformations': keptByAnOlderNode, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('button', { name: ALBIES_EXAMPLE }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    chooseInTree('catalogue', 'catalogue');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'a' });
    chooseInTree('catalogue', 'a');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'b' });
    chooseInTree('catalogue', 'b');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(
      ignoredTargetWords([{ name: 'Rule 1', bucket: 'catalogue', sent: 'a/b', kept: '' }]),
    );
    expect(alert.textContent).toContain('An older node ignored the target sub-bucket');
    expect(alert.textContent).toContain('Rule 1 was saved into bucket catalogue itself, not into catalogue/a/b');
    expect(screen.queryByText(TRANSFORMS_SAVED)).toBeNull();
    // The form is closed and the list shows the rule as it was kept: into the bucket itself.
    expect(screen.queryByRole('form', { name: /name transformation$/ })).toBeNull();
    expect(rowOf('Rule 1').textContent).toContain('catalogue/023123/<GUID>.jpg');
    expect(rowOf('Rule 1').textContent).not.toContain('catalogue/a/b');
    expect(api.callsTo('PUT', '/buckets/photos/transformations')).toHaveLength(1);
  });

  it('says so when an older node kept an edited rule, or a switched one, without its target sub-bucket', async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    node([saved, SCANS], { 'PUT /buckets/photos/transformations': keptByAnOlderNode, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('Rule 2')).getByRole('switch', { name: 'Rule 2 is on' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('items was saved into bucket catalogue itself, not into catalogue/a/b');
    expect(alert.textContent).not.toContain('Rule 2 was saved');
    expect(screen.queryByText(/Turned Rule 2 on/)).toBeNull();
    expect(rowOf('items').textContent).toContain(ALBIE_SENTENCE);
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDefined();
  });
});

describe('trying a name', () => {
  it('shows what each rule makes of it, or why it would not copy it', async () => {
    const api = node([ALBIE, { ...SCANS, enabled: true }], {
      'POST /buckets/photos/transformations/test': () =>
        json(200, {
          results: [
            {
              rule_id: ALBIE_ID,
              label: 'items',
              target_bucket: 'catalogue',
              matched: true,
              item: '023123',
              sequence: '1',
              extension: 'jpg',
              target_key: '023123/00000000-0000-8000-8000-000000000000.jpg',
            },
            { rule_id: SCANS_ID, target_bucket: 'archive', matched: false, reason: 'prefix' },
          ],
        }),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    const box = await screen.findByRole('form', { name: 'Try a name' });
    fireEvent.change(within(box).getByLabelText('File name or key'), { target: { value: '0231231.jpg' } });
    fireEvent.click(within(box).getByRole('button', { name: 'Try' }));

    const results = await screen.findByRole('list', { name: 'What the rules make of 0231231.jpg' });
    const [first, second] = within(results).getAllByRole('listitem');
    expect(first?.textContent).toBe(
      'items: copied to catalogue/023123/00000000-0000-8000-8000-000000000000.jpg - item 023123, sequence 1, extension jpg',
    );
    expect(second?.textContent).toBe('Rule 2: not copied: the key is not under scans/');
    const [tried] = api.callsTo('POST', '/buckets/photos/transformations/test');
    expectSentAsAChange(tried);
    expect(bodyOf(tried)).toEqual({ name: '0231231.jpg' });
  });

  it('says where a rule into a sub-bucket copies a name: under the sub-bucket', async () => {
    node([{ ...ALBIE, target_sub_bucket: 'a/b' }], {
      'POST /buckets/photos/transformations/test': () =>
        json(200, {
          results: [
            {
              rule_id: ALBIE_ID,
              label: 'items',
              target_bucket: 'catalogue',
              target_sub_bucket: 'a/b',
              matched: true,
              item: '023123',
              sequence: '1',
              extension: 'jpg',
              target_key: 'a/b/023123/00000000-0000-8000-8000-000000000000.jpg',
            },
          ],
        }),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    const box = await screen.findByRole('form', { name: 'Try a name' });
    fireEvent.change(within(box).getByLabelText('File name or key'), { target: { value: '0231231.jpg' } });
    fireEvent.click(within(box).getByRole('button', { name: 'Try' }));
    const results = await screen.findByRole('list', { name: 'What the rules make of 0231231.jpg' });
    expect(within(results).getByRole('listitem').textContent).toBe(
      'items: copied to catalogue/a/b/023123/00000000-0000-8000-8000-000000000000.jpg - item 023123, sequence 1, extension jpg',
    );
  });

  it('says a name that does not fit, a reason it does not know as it is, and no rule turned on', async () => {
    const api = node([ALBIE], {
      'POST /buckets/photos/transformations/test': () =>
        json(200, {
          results: [
            { rule_id: ALBIE_ID, label: 'items', target_bucket: 'catalogue', matched: false, reason: 'pattern' },
            { rule_id: SCANS_ID, target_bucket: 'archive', matched: false, reason: 'too_long' },
          ],
        }),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    const box = await screen.findByRole('form', { name: 'Try a name' });
    fireEvent.change(within(box).getByLabelText('File name or key'), { target: { value: 'readme.txt' } });
    fireEvent.click(within(box).getByRole('button', { name: 'Try' }));
    const results = await screen.findByRole('list', { name: 'What the rules make of readme.txt' });
    expect(within(results).getAllByRole('listitem').map((item) => item.textContent)).toEqual([
      'items: not copied: the name does not fit the pattern',
      `Rule ${SCANS_ID}: not copied: too_long`,
    ]);

    api.on({ 'POST /buckets/photos/transformations/test': () => json(200, { results: [] }) });
    fireEvent.click(within(box).getByRole('button', { name: 'Try' }));
    expect(await screen.findByText('No rule is turned on: nothing would be copied.')).toBeDefined();
  });
});

describe('the status and Run now', () => {
  it('shows how the copies are getting on, with the skips in words, and asks again', async () => {
    const api = node([ALBIE]);
    render(<TransformationsSection bucket="photos" />);
    unfold();

    const status = await screen.findByLabelText('Status of the name transformations');
    expect(status.textContent).toContain('Working.');
    expect(status.textContent).toContain('3 waiting (the oldest written');
    expect(status.textContent).toContain('copied · 4 copied before · 2 failed and tried again');
    expect(status.textContent).toContain(
      "Skipped: no enabled rule fits the name (17); the object is encrypted with a customer's key, which is never read (1).",
    );
    expect(status.textContent).not.toContain('never dealt with');

    api.on({
      'GET /buckets/photos/transformations/status': () =>
        json(200, {
          ...STATUS,
          state: 'stalled',
          pending: 9,
          lost: 5,
          skipped: [],
          last_error_class: 'unavailable',
        }),
    });
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => {
      expect(screen.getByLabelText('Status of the name transformations').textContent).toContain('Stalled');
    });
    const after = screen.getByLabelText('Status of the name transformations').textContent;
    expect(after).toContain('9 waiting');
    expect(after).toContain('5 never dealt with');
    expect(after).toContain('The last failure: unavailable.');
    expect(after).not.toContain('Skipped');
    expect(api.callsTo('GET', '/buckets/photos/transformations/status')).toHaveLength(2);
  });

  it('says in a line that the caller may not see the status', async () => {
    node([ALBIE], { 'GET /buckets/photos/transformations/status': DENIED });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    expect(
      await screen.findByText('You may not see how the name transformations of this bucket are getting on.'),
    ).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('starts a run with a prefix and points to Activities', async () => {
    const api = node([ALBIE], {
      'POST /buckets/photos/transformations/runs': () =>
        json(202, {
          id: 'run-1',
          node: 'node-1',
          kind: 'transform-run',
          bucket: 'photos',
          prefix: 'old/',
          initiator: OWNER,
          state: 'queued',
          created_at: SET_AT,
          total: -1,
          listed: 0,
          deleted: 0,
          failed: 0,
          skipped: 0,
          refusals: [],
          threads: 0,
          connections: 0,
          bytes: 0,
          bytes_total: -1,
          may_cancel: true,
        }),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    const run = await screen.findByRole('form', { name: 'Run the name transformations now' });
    fireEvent.change(within(run).getByLabelText('Only keys beginning with (optional)'), { target: { value: 'old/' } });
    fireEvent.click(within(run).getByRole('button', { name: 'Run now' }));

    const link = await screen.findByRole('link', { name: 'Activities' });
    expect(link.getAttribute('href')).toBe('#/settings/activities');
    expect(link.closest('p')?.textContent).toBe('Started - see Activities to follow it.');
    const [started] = api.callsTo('POST', '/buckets/photos/transformations/runs');
    expectSentAsAChange(started);
    expect(bodyOf(started)).toEqual({ prefix: 'old/' });
  });

  it('says that a run is already under way', async () => {
    node([ALBIE], {
      'POST /buckets/photos/transformations/runs': () => refusal(409, 'Conflict', 'Conflict'),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    const run = await screen.findByRole('form', { name: 'Run the name transformations now' });
    fireEvent.click(within(run).getByRole('button', { name: 'Run now' }));
    expect((await screen.findByRole('alert')).textContent).toContain(
      "A run of this bucket's transformations is already under way: see Activities.",
    );
  });

  it('sends a run of the whole bucket without a prefix, and says why it was refused', async () => {
    const api = node([{ ...ALBIE, enabled: false }], {
      'POST /buckets/photos/transformations/runs': () =>
        refusedWith(400, 'InvalidArgument', 'Invalid argument', 'no enabled rule'),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    const run = await screen.findByRole('form', { name: 'Run the name transformations now' });
    fireEvent.click(within(run).getByRole('button', { name: 'Run now' }));
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Bucket photos has no rule turned on to run.');
    expect(alert.textContent).toContain('no enabled rule');
    expect(bodyOf(api.callsTo('POST', '/buckets/photos/transformations/runs')[0])).toEqual({});
    expect(screen.queryByRole('link', { name: 'Activities' })).toBeNull();
  });
});
