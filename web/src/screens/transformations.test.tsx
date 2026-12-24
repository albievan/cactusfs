import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import type { TransformRule, TransformRuleV2, TransformStatus } from '../api/client';
import { App } from '../App';
import { CSRF_TOKEN, json, noContent, refusal, signedIn, type Call, type Handler } from '../test/fakeApi';
import { MAX_TARGET_SUB_BUCKET_DEPTH } from '../ui/subBucketPages';
import { targetTooDeepWords } from '../ui/SubBucketTree';
import { PART_LENGTH_RULE, partDraftsOf, placeOfPart } from '../ui/NameParts';
import { NUMBER_WIDTH_RULE, paddedNumberOf } from '../ui/TargetTemplate';
import {
  exampleOf,
  forSending,
  legacyOf,
  missReasonOf,
  ownerOf,
  partsWords,
  ruleSentenceOf,
  skipReasonOf,
  transformSentenceOf,
  sequenceGuideExample,
  sequenceGuideOf,
  sequenceGuideTemplate,
  usesVersion4,
  warningOf,
} from '../ui/transforms';
import {
  ALBIES_EXAMPLE,
  AROUND_NEEDS_LEVEL_14,
  BUILDER_NEEDS_LEVEL_15,
  FIRST_SIX_THE_ITEM,
  FOLDER_ITEM_NUMBERED,
  LAST_THREE_A_SUB_BUCKET,
  LAST_THREE_IGNORED,
  GUIDE_BEFORE_NEEDED,
  GUIDE_TEXT_RULE,
  SEQUENCE_THEN_ITEM,
  needsLevel15,
  AROUND_TOO_DEEP,
  deepestPathBytes,
  deepestPathWords,
  folderMadeWords,
  folderTargetWords,
  ignoredAroundWords,
  ignoredTargetWords,
  ITEM_LENGTH_RULE,
  namesMetadataLevel,
  SEQUENCE_LENGTH_RULE,
  SUB_BUCKET_CHOICE_NEEDS_LEVEL_12,
  SUB_BUCKET_LEVEL_NOT_KNOWN,
  TARGET_PREFIX_RULE,
  TARGET_SUFFIX_RULE,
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

/**
 * A rule of the form of `/transformations` as `/transformation-rules` has
 * it (PLAN AS.8): the form the console reads and sends every rule in.
 */
function v2(rule: TransformRule): TransformRuleV2 {
  return {
    ...(rule.id === undefined ? {} : { id: rule.id }),
    ...(rule.label === undefined ? {} : { label: rule.label }),
    enabled: rule.enabled,
    scope: rule.prefix === undefined ? {} : { prefix: rule.prefix },
    pattern: rule.pattern,
    target: {
      bucket: rule.target_bucket,
      ...(rule.target_sub_bucket === undefined ? {} : { sub_bucket: rule.target_sub_bucket }),
      ...(rule.target_prefix === undefined ? {} : { prefix: rule.target_prefix }),
      ...(rule.target_suffix === undefined ? {} : { suffix: rule.target_suffix }),
    },
  };
}

/**
 * A rule of `/transformation-rules` as the form of `/transformations` has
 * it: the test fails for a rule that says more than a rule of a pattern -
 * a name builder, a template, `exclude_nested`, or `numbered` sent back.
 */
function legacy(rule: TransformRuleV2): TransformRule {
  const { id, label, enabled, scope, pattern, target, ...more } = rule;
  expect(more).toEqual({});
  const { prefix, ...moreScope } = scope;
  expect(moreScope).toEqual({});
  const { bucket, sub_bucket: subBucket, prefix: before, suffix: after, ...moreTarget } = target;
  expect(moreTarget).toEqual({});
  if (pattern === undefined) {
    throw new Error('a rule without a pattern');
  }
  return {
    ...(id === undefined ? {} : { id }),
    ...(label === undefined ? {} : { label }),
    enabled,
    ...(prefix === undefined ? {} : { prefix }),
    pattern,
    target_bucket: bucket,
    ...(subBucket === undefined ? {} : { target_sub_bucket: subBucket }),
    ...(before === undefined ? {} : { target_prefix: before }),
    ...(after === undefined ? {} : { target_suffix: after }),
  };
}

/** The rules a PUT sent, each as a rule of a pattern. */
function sentRules(call: Call | undefined): TransformRule[] {
  return (bodyOf(call) as { rules: TransformRuleV2[] }).rules.map(legacy);
}

/** The body a PUT of these rules of a pattern is sent with. */
function body(rules: TransformRule[]): { rules: TransformRuleV2[] } {
  return { rules: rules.map(v2) };
}

/** A rule as the API answers it: with `numbered`, which the console never sends back. */
function answered(rule: TransformRuleV2): TransformRuleV2 {
  return { ...rule, numbered: rule.target.template?.includes('{n') === true };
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
    'GET /buckets/photos/transformation-rules': () =>
      json(
        200,
        rules.length === 0
          ? { version: 1, rules: [] }
          : { version: 1, rules: rules.map((rule) => answered(v2(rule))), owner: OWNER, set_at: SET_AT },
      ),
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
  const sent = bodyOf(call) as { rules: TransformRuleV2[] };
  return json(200, {
    version: sent.rules.some((rule) => rule.name !== undefined || rule.target.template !== undefined) ? 4 : 1,
    rules: sent.rules.map((rule, index) => answered({ ...rule, id: rule.id ?? String(index).padStart(32, 'c') })),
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
  photos: { '': ['items'], items: ['chairs'], 'items/chairs': [] },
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

describe('Transformations, a tab beside Bucket details that drops down (PLAN BG.1, BM.1)', () => {
  it('follows Bucket details in a strip of tabs, closed at first, reads nothing until opened, and keeps what it read', async () => {
    const api = node([ALBIE, SCANS], {
      'GET /buckets/photos/objects': () => json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
    });
    window.location.hash = '#/buckets/photos';
    render(<App />);

    const strip = await screen.findByRole('group', { name: 'About this bucket' });
    // Two tabs, Bucket details first; both closed, no panel shown.
    const tabs = within(strip).getAllByRole('button');
    expect(tabs.map((tab) => tab.textContent)).toEqual(['Bucket details', 'Transformations']);
    const [details, toggle] = tabs as [HTMLElement, HTMLElement];
    expect(details.getAttribute('aria-expanded')).toBe('false');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(toggle.getAttribute('title')).toBe('Show the name transformations of this bucket');
    expect(screen.queryByRole('region', { name: 'Transformations' })).toBeNull();
    expect(screen.queryByRole('region', { name: 'Bucket details' })).toBeNull();
    const body = document.getElementById(toggle.getAttribute('aria-controls') ?? '');
    expect(body?.hidden).toBe(true);
    expect(api.callsTo('GET', '/buckets/photos/transformation-rules')).toHaveLength(0);

    fireEvent.click(toggle);
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(toggle.getAttribute('title')).toBe('Hide the name transformations of this bucket');
    expect(body?.hidden).toBe(false);
    const card = screen.getByRole('region', { name: 'Transformations' });
    expect(card).toBe(body);
    expect(await within(card).findByRole('list', { name: 'Name transformations of bucket photos' })).toBeDefined();
    expect(api.callsTo('GET', '/buckets/photos/transformation-rules')).toHaveLength(1);

    // One panel at a time: opening Bucket details closes Transformations, and
    // Bucket details does not hold the transformations.
    fireEvent.click(details);
    expect(details.getAttribute('aria-expanded')).toBe('true');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(body?.hidden).toBe(true);
    const detailsPanel = screen.getByRole('region', { name: 'Bucket details' });
    expect(within(detailsPanel).queryByText('Transformations')).toBeNull();
    // Pressing the open tab closes it.
    fireEvent.click(details);
    expect(details.getAttribute('aria-expanded')).toBe('false');
    expect(screen.queryByRole('region', { name: 'Bucket details' })).toBeNull();

    // Opened again, what was read stays, and is not read again.
    fireEvent.click(toggle);
    expect(within(card).getByRole('list', { name: 'Name transformations of bucket photos' })).toBeDefined();
    expect(api.callsTo('GET', '/buckets/photos/transformation-rules')).toHaveLength(1);

    // Escape, from inside the panel, closes it and gives the keyboard back to its tab.
    fireEvent.keyDown(within(card).getByRole('button', { name: 'Add rule' }), { key: 'Escape' });
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(body?.hidden).toBe(true);
    expect(document.activeElement).toBe(toggle);
  });

  it('shows who may not read the rules what the section showed them', async () => {
    signedIn({ 'GET /buckets/photos/transformation-rules': DENIED });
    render(<TransformationsSection bucket="photos" />);
    unfold();
    expect(await screen.findByText('You may not see the name transformations of this bucket.')).toBeDefined();
    expect(screen.getByRole('region', { name: 'Transformations' })).toBeDefined();
  });
});

describe('the name transformations of a bucket', () => {
  it('are folded until asked for, then shown a sentence each, with the owner, a switch, Edit and Remove', async () => {
    const api = node([ALBIE, SCANS]);
    render(<TransformationsSection bucket="photos" />);
    expect(api.callsTo('GET', '/buckets/photos/transformation-rules')).toHaveLength(0);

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
    signedIn({ 'GET /buckets/photos/transformation-rules': DENIED });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    expect(await screen.findByText('You may not see the name transformations of this bucket.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add rule' })).toBeNull();
  });

  it('adds a rule built from parts, sending the whole list with its pattern as a change', async () => {
    const api = node([SCANS], { 'PUT /buckets/photos/transformation-rules': kept });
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
    const [put] = api.callsTo('PUT', '/buckets/photos/transformation-rules');
    expectSentAsAChange(put);
    const withoutId: TransformRule = { ...ALBIE };
    delete withoutId.id;
    expect(bodyOf(put)).toEqual(body([SCANS, withoutId]));
    expect(screen.queryByRole('form', { name: 'New name transformation' })).toBeNull();
    expect(rowOf('items').textContent).toContain(ALBIE_SENTENCE);
    // The answer's owner is shown: who saved the rules.
    expect(screen.getByText(/Copies are made as bob/)).toBeDefined();
    // The keyboard goes back to "Add rule" in an effect once that button is
    // drawn again, which may be a render after the saved message (PLAN BJ.9).
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Add rule' })));
  });

  it('builds a rule of letters and digits in a folder, without an extension', async () => {
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept });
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
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual(body([
        {
          enabled: true,
          prefix: 'incoming/',
          pattern: { item_length: 3, item_class: 'alnum', sequence_length: 0, extension: 'none' },
          target_bucket: 'photos',
        },
      ]));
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
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(0);
  });

  it('shows the sub-buckets of the target bucket as a tree once one is chosen, and sends the one chosen', async () => {
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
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
    // Only sub-buckets were read, and the folders of each level from its
    // listing (Albie, 2026-12-18) - never an object of the target.
    await waitFor(() => {
      expect(within(targetTree('catalogue')).getByRole('treeitem', { name: 'b' }).hasAttribute('aria-expanded')).toBe(
        false,
      );
    });
    const ofCatalogue = api.calls.filter((call) => call.path.startsWith('/buckets/catalogue'));
    expect(ofCatalogue.filter((call) => call.path !== '/buckets/catalogue/objects').map((call) => call.path)).toEqual(
      Array(3).fill('/buckets/catalogue/subbucket-pages'),
    );
    for (const listing of ofCatalogue.filter((call) => call.path === '/buckets/catalogue/objects')) {
      expect(listing.query.get('delimiter')).toBe('/');
    }

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const [put] = api.callsTo('PUT', '/buckets/photos/transformation-rules');
    expectSentAsAChange(put);
    const sent = sentRules(put)[0];
    expect(sent?.target_bucket).toBe('catalogue');
    expect(sent?.target_sub_bucket).toBe('a/b');
    expect(rowOf('Rule 1').textContent).toContain('catalogue/a/b/023123/<GUID>.jpg');
  });

  it('goes back to the bucket itself when another bucket is chosen, and sends no target sub-bucket for it', async () => {
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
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
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent?.target_bucket).toBe('archive');
    expect(sent !== undefined && 'target_sub_bucket' in sent).toBe(false);
  });

  it("shows a rule's saved target sub-bucket opened and chosen in the tree when it is edited, and keeps it", async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    const api = node([saved], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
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
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual(body([{ ...saved, pattern: { ...ALBIE.pattern, item_length: 5 } }]));
  });

  it('sends no target sub-bucket once the bucket itself is chosen for a rule saved with one', async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    const api = node([saved], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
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
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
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
    const api = node([ALBIE, SCANS], { 'PUT /buckets/photos/transformation-rules': kept });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    expect((within(form()).getByLabelText('Item: characters') as HTMLInputElement).value).toBe('6');
    typeIn('Item: characters', '5');
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));

    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual(body([{ ...ALBIE, pattern: { ...ALBIE.pattern, item_length: 5 } }, SCANS]));
  });

  it('turns a rule on with its switch, sending the whole list', async () => {
    const api = node([ALBIE, SCANS], { 'PUT /buckets/photos/transformation-rules': kept });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('Rule 2')).getByRole('switch', { name: 'Rule 2 is on' }));

    expect(await screen.findByText('Turned Rule 2 on.')).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/transformation-rules');
    expectSentAsAChange(put);
    expect(bodyOf(put)).toEqual(body([ALBIE, { ...SCANS, enabled: true }]));
  });

  it('removes a rule by sending the others, and the last one by removing the rules', async () => {
    const api = node([ALBIE, SCANS], {
      'PUT /buckets/photos/transformation-rules': kept,
      'DELETE /buckets/photos/transformation-rules': () => noContent(),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('Rule 2')).getByRole('button', { name: 'Remove' }));
    fireEvent.click(within(rowOf('Rule 2')).getByRole('button', { name: 'Yes, remove' }));
    expect(await screen.findByText('Removed Rule 2.')).toBeDefined();
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual(body([ALBIE]));

    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Remove' }));
    expect(
      within(rowOf('items')).getByRole('group', { name: 'Remove items, the last name transformation of bucket photos?' }),
    ).toBeDefined();
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Yes, remove' }));
    expect(await screen.findByText(/Removed items, the last name transformation of bucket photos/)).toBeDefined();
    const deletes = api.callsTo('DELETE', '/buckets/photos/transformation-rules');
    expect(deletes).toHaveLength(1);
    expectSentAsAChange(deletes[0]);
    // No PUT with an empty list: the contract asks for 1 to 100 rules.
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(1);
    expect(screen.getByText(/This bucket has no name transformations/)).toBeDefined();
    expect(screen.queryByText(/Copies are made as/)).toBeNull();
  });

  it('shows the detail of a rule the API refuses, and keeps the form as typed', async () => {
    node([], {
      'PUT /buckets/photos/transformation-rules': () =>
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
    node([ALBIE], { 'PUT /buckets/photos/transformation-rules': DENIED });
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
      'PUT /buckets/photos/transformation-rules': (call) =>
        sentRules(call)[0]?.target_bucket === 'archive' ? DENIED() : kept(call),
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
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(2);
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDefined();
  });

  it('stays changeable when a 403 is for the CSRF token', async () => {
    node([ALBIE], {
      'PUT /buckets/photos/transformation-rules': () => refusal(403, 'CSRFTokenInvalid', 'CSRF token invalid'),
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
  const sent = bodyOf(call) as { rules: TransformRuleV2[] };
  return json(200, {
    version: 1,
    rules: sent.rules.map((rule, index) => {
      const { sub_bucket: ignored, ...target } = rule.target;
      void ignored;
      return { ...rule, target, id: rule.id ?? String(index).padStart(32, 'c') };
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
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept, ...treeRoutesWithDepth(depth) });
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
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent?.target_bucket).toBe('catalogue');
    expect(sent !== undefined && 'target_sub_bucket' in sent).toBe(false);
  });

  it('still shows the sub-bucket of a rule saved with one, keeps it, or moves it into the bucket itself', async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    const api = node([saved], {
      'PUT /buckets/photos/transformation-rules': kept,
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
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual(body([ALBIE]));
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
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept, ...treeRoutesWithDepth(DENIED) });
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
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent?.target_sub_bucket).toBe('a');
  });

  it('says so when an older node saved a new rule without its target sub-bucket, and shows what was kept', async () => {
    const api = node([], { 'PUT /buckets/photos/transformation-rules': keptByAnOlderNode, ...TREE_ROUTES });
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
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(1);
  });

  it('says so when an older node kept an edited rule, or a switched one, without its target sub-bucket', async () => {
    const saved: TransformRule = { ...ALBIE, target_sub_bucket: 'a/b' };
    node([saved, SCANS], { 'PUT /buckets/photos/transformation-rules': keptByAnOlderNode, ...TREE_ROUTES });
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

describe('a target sub-bucket when the deployment has no limit of depth (ADR-0047, PLAN AP.8)', () => {
  /** The chain d1/d2/…/d16 of catalogue, one sub-bucket a level. */
  const CHAIN = Array.from({ length: 16 }, (_, index) => `d${String(index + 1)}`);
  const pathAt = (depth: number) => CHAIN.slice(0, depth).join('/');

  const deepPages: Handler = (call) => {
    const parent = call.query.get('parent') ?? '';
    const depth = parent === '' ? 0 : parent.split('/').length;
    const name = CHAIN[depth];
    const prefix = call.query.get('prefix') ?? '';
    return json(200, {
      items:
        name === undefined || !name.startsWith(prefix) ? [] : [{ name, path: pathAt(depth + 1), created_at: SET_AT }],
    });
  };

  /** The row of a node of the tree. */
  function rowOfNode(name: string): HTMLElement {
    const row = within(targetTree('catalogue')).getByRole('treeitem', { name }).querySelector(':scope > .sbt-row');
    if (!(row instanceof HTMLElement)) {
      throw new Error(`no row for ${name}`);
    }
    return row;
  }

  it('opens level 16, and keeps a target at most 14 levels deep: one at level 15 cannot be chosen', async () => {
    const api = node([], {
      'PUT /buckets/photos/transformation-rules': kept,
      ...TREE_ROUTES,
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15, unlimited: true }),
      'GET /buckets/catalogue/subbucket-pages': deepPages,
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();
    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    await within(form()).findByRole('tree', { name: 'Target sub-bucket in bucket catalogue' });

    // Down to level 14, each chosen in its turn: choosing opens it.
    chooseInTree('catalogue', 'catalogue');
    for (let depth = 1; depth <= 14; depth += 1) {
      await within(targetTree('catalogue')).findByRole('treeitem', { name: CHAIN[depth - 1] });
      chooseInTree('catalogue', CHAIN[depth - 1] ?? '');
    }
    await waitFor(() => {
      expect(whereTheCopiesGo()).toContain(`catalogue › ${CHAIN.slice(0, 14).join(' › ')}`);
    });

    // Level 15 is there and opens - its sub-buckets are read with all 15 levels as the parent - but is not chosen.
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'd15' });
    const toggle = rowOfNode('d15').querySelector('.sbt-toggle');
    if (!(toggle instanceof HTMLElement)) {
      throw new Error('no toggle for d15');
    }
    fireEvent.click(toggle);
    expect(await within(targetTree('catalogue')).findByRole('treeitem', { name: 'd16' })).toBeDefined();
    expect(
      api.callsTo('GET', '/buckets/catalogue/subbucket-pages').some((call) => call.query.get('parent') === pathAt(15)),
    ).toBe(true);

    const words = targetTooDeepWords(pathAt(15), MAX_TARGET_SUB_BUCKET_DEPTH);
    expect(words).toContain("a transformation's target is at most 14 levels deep");
    expect(rowOfNode('d15').getAttribute('title')).toBe(words);
    chooseInTree('catalogue', 'd15');
    expect(within(form()).getByText(words, { selector: '.sbt-why' })).toBeDefined();
    expect(whereTheCopiesGo()).not.toContain('d15');

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent?.target_sub_bucket).toBe(pathAt(14));
  });
});

describe('trying a name', () => {
  it('shows what each rule makes of it, or why it would not copy it', async () => {
    const api = node([ALBIE, { ...SCANS, enabled: true }], {
      'POST /buckets/photos/transformation-rules/test': () =>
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
    const [tried] = api.callsTo('POST', '/buckets/photos/transformation-rules/test');
    expectSentAsAChange(tried);
    expect(bodyOf(tried)).toEqual({ name: '0231231.jpg' });
  });

  it('says where a rule into a sub-bucket copies a name: under the sub-bucket', async () => {
    node([{ ...ALBIE, target_sub_bucket: 'a/b' }], {
      'POST /buckets/photos/transformation-rules/test': () =>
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
      'POST /buckets/photos/transformation-rules/test': () =>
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

    api.on({ 'POST /buckets/photos/transformation-rules/test': () => json(200, { results: [] }) });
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

describe('a folder of the target bucket as the target (Albie, 2026-12-18)', () => {
  /**
   * The folders uploads made in catalogue, by the prefix of the level: a/
   * and m/ are sub-buckets; inventory/ and tenant-logos/ are not, nor is
   * Logos/ or a_b/, which no sub-bucket can be named; inside a, b/ is a
   * sub-bucket and pics/ is not.
   */
  const FOLDERS: Record<string, string[]> = {
    '': ['Logos/', 'a/', 'a_b/', 'inventory/', 'm/', 'tenant-logos/'],
    'a/': ['a/b/', 'a/pics/'],
  };

  function listing(call: Call): Response {
    return json(200, {
      objects: [],
      common_prefixes: FOLDERS[call.query.get('prefix') ?? ''] ?? [],
      truncated: false,
      access_included: false,
    });
  }

  /** A node with the target tree, the folders of catalogue, and the answers a test adds. */
  function withFolders(more: Record<string, Handler> = {}) {
    return node([], {
      'PUT /buckets/photos/transformation-rules': kept,
      ...TREE_ROUTES,
      'GET /buckets/catalogue/objects': listing,
      'PUT /buckets/catalogue/subbuckets/tenant-logos': () => json(200, { name: 'tenant-logos', created_at: SET_AT }),
      'PUT /buckets/catalogue/subbuckets/a%2Fpics': () => json(200, { name: 'pics', path: 'a/pics', created_at: SET_AT }),
      ...more,
    });
  }

  /** Opens a new rule for catalogue, with the tree of its top level opened. */
  async function newRuleIntoCatalogue() {
    render(<TransformationsSection bucket="photos" />);
    unfold();
    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('button', { name: ALBIES_EXAMPLE }));
    const target = await within(form()).findByRole('combobox', { name: 'Target bucket' });
    fireEvent.change(target, { target: { value: 'catalogue' } });
    chooseInTree('catalogue', 'catalogue');
    return within(targetTree('catalogue')).findByRole('treeitem', { name: 'tenant-logos' });
  }

  /** The names of the children of the bucket, in the order the tree shows them. */
  function topLevel(): string[] {
    const root = within(targetTree('catalogue')).getByRole('treeitem', { name: 'catalogue' });
    const group = root.querySelector(':scope > [role="group"]');
    return [...(group?.querySelectorAll(':scope > [role="treeitem"]') ?? [])].map(
      (item) => item.getAttribute('aria-label') ?? '',
    );
  }

  it('lists the folders that are not sub-buckets beside the sub-buckets, marked, each once, never opened', async () => {
    withFolders();
    const folder = await newRuleIntoCatalogue();
    expect(topLevel()).toEqual(['a', 'inventory', 'm', 'tenant-logos']);
    expect(folder.hasAttribute('aria-expanded')).toBe(false);
    expect(folder.textContent).toContain('folder');
    expect(folder.querySelector('.bi-folder')).not.toBeNull();
    const described = (folder.getAttribute('aria-describedby') ?? '').split(' ');
    expect(described.map((id) => document.getElementById(id)?.textContent)).toContain('A folder, not a sub-bucket yet.');
    // A sub-bucket is not marked.
    const a = within(targetTree('catalogue')).getByRole('treeitem', { name: 'a' });
    expect(a.querySelector(':scope > .sbt-row .sbt-folder-badge')).toBeNull();
  });

  it('makes a folder chosen a sub-bucket, create only, before the rule is saved into it', async () => {
    const api = withFolders();
    await newRuleIntoCatalogue();
    chooseInTree('catalogue', 'tenant-logos');
    expect(within(form()).getByText(folderTargetWords('catalogue', 'tenant-logos'))).toBeDefined();
    expect(folderTargetWords('catalogue', 'tenant-logos')).toBe(
      'tenant-logos is a folder, not a sub-bucket yet: saving the rule makes it a sub-bucket of catalogue (you need to be allowed to create sub-buckets there).',
    );
    expect(whereTheCopiesGo()).toBe('catalogue › tenant-logos › <item>/<GUID>.<ext>');
    // Chosen, a folder is not read for sub-buckets: it has none.
    expect(
      api.callsTo('GET', '/buckets/catalogue/subbucket-pages').some((call) => call.query.get('parent') === 'tenant-logos'),
    ).toBe(false);

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const made = api.calls.findIndex((call) => call.method === 'PUT' && call.path === '/buckets/catalogue/subbuckets/tenant-logos');
    const saved = api.calls.findIndex((call) => call.method === 'PUT' && call.path === '/buckets/photos/transformation-rules');
    expect(made).toBeGreaterThanOrEqual(0);
    expect(made).toBeLessThan(saved);
    const put = api.calls[made];
    expectSentAsAChange(put);
    expect(put?.headers.get('If-None-Match')).toBe('*');
    expect(put?.body).toBe('{}');
    const sent = sentRules(api.calls[saved])[0];
    expect(sent?.target_bucket).toBe('catalogue');
    expect(sent?.target_sub_bucket).toBe('tenant-logos');
  });

  it('offers the folders inside an opened sub-bucket, and makes one chosen there by its whole path', async () => {
    const api = withFolders();
    await newRuleIntoCatalogue();
    chooseInTree('catalogue', 'a');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'pics' });
    expect(within(targetTree('catalogue')).getAllByRole('treeitem', { name: 'b' })).toHaveLength(1);
    chooseInTree('catalogue', 'pics');
    expect(within(form()).getByText(folderTargetWords('catalogue', 'a/pics'))).toBeDefined();
    expect(folderTargetWords('catalogue', 'a/pics')).toContain('makes it a sub-bucket of catalogue/a ');

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(api.callsTo('PUT', '/buckets/catalogue/subbuckets/a%2Fpics')).toHaveLength(1);
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent?.target_sub_bucket).toBe('a/pics');
  });

  it('does not save the rule when the folder could not be made a sub-bucket (403), and says why', async () => {
    const api = withFolders({
      'PUT /buckets/catalogue/subbuckets/tenant-logos': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    await newRuleIntoCatalogue();
    chooseInTree('catalogue', 'tenant-logos');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain(
      'You may not create sub-buckets in bucket catalogue, so folder tenant-logos was not made a sub-bucket and the rule was not saved.',
    );
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(0);
    // Nothing was made, so nothing is said to stay.
    expect(within(form()).queryByText(/is now a registered sub-bucket/)).toBeNull();
    // The form stays as it was, changeable.
    expect(screen.queryByText(/they are shown, not offered for change/)).toBeNull();
    expect(within(form()).getByRole('button', { name: 'Save rule' })).toBeDefined();
  });

  it('says that a folder made a sub-bucket stays one when the rules are then refused, and makes it once', async () => {
    const api = withFolders({
      'PUT /buckets/photos/transformation-rules': () =>
        refusedWith(400, 'InvalidArgument', 'Invalid request', 'rule 0: the label is too long'),
    });
    await newRuleIntoCatalogue();
    chooseInTree('catalogue', 'tenant-logos');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain('rule 0: the label is too long');
    expect(within(form()).getByText(folderMadeWords('catalogue', 'tenant-logos'))).toBeDefined();
    expect(folderMadeWords('catalogue', 'tenant-logos')).toBe(
      'Folder tenant-logos is now a registered sub-bucket of bucket catalogue, though the rule was not saved: it stays one, and saving the rule again uses it. Delete it under Sub-buckets if it is not wanted.',
    );
    expect(folderMadeWords('catalogue', 'a/pics')).toContain('a registered sub-bucket of sub-bucket a of bucket catalogue,');
    expect(api.callsTo('PUT', '/buckets/catalogue/subbuckets/tenant-logos')).toHaveLength(1);
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(1);
  });

  it('says nothing of a folder made when the rules are saved', async () => {
    withFolders();
    await newRuleIntoCatalogue();
    chooseInTree('catalogue', 'tenant-logos');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(screen.queryByText(/is now a registered sub-bucket/)).toBeNull();
  });

  it('says that there may be more folders at a level whose listing was not read whole, and only there', async () => {
    withFolders({
      'GET /buckets/catalogue/objects': (call) => {
        const prefix = call.query.get('prefix') ?? '';
        return json(200, {
          objects: [],
          common_prefixes: FOLDERS[prefix] ?? [],
          truncated: prefix === '',
          access_included: false,
        });
      },
    });
    await newRuleIntoCatalogue();
    const words =
      'Only the first 1000 keys and folders of bucket catalogue were read: there may be more folders, not shown here.';
    expect(within(targetTree('catalogue')).getByText(words)).toBeDefined();
    // It describes the level it is said of.
    const root = within(targetTree('catalogue')).getByRole('treeitem', { name: 'catalogue' });
    const described = (root.getAttribute('aria-describedby') ?? '')
      .split(' ')
      .map((id) => document.getElementById(id)?.textContent);
    expect(described).toContain(words);
    // Inside a the listing was read whole: nothing is said of it.
    chooseInTree('catalogue', 'a');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'pics' });
    expect(within(targetTree('catalogue')).queryByText(/folders of a were read/)).toBeNull();
    expect(within(targetTree('catalogue')).getAllByText(/there may be more folders/)).toHaveLength(1);
  });

  it('counts a folder that became a sub-bucket meanwhile (409 SubBucketExists) as made, and saves the rule', async () => {
    const api = withFolders({
      'PUT /buckets/catalogue/subbuckets/tenant-logos': () => refusal(409, 'SubBucketExists', 'Sub-bucket exists'),
    });
    await newRuleIntoCatalogue();
    chooseInTree('catalogue', 'tenant-logos');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    expect(await screen.findByText(TRANSFORMS_SAVED)).toBeDefined();
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent?.target_sub_bucket).toBe('tenant-logos');
  });

  it('makes nothing when a sub-bucket is chosen after a folder', async () => {
    const api = withFolders();
    await newRuleIntoCatalogue();
    chooseInTree('catalogue', 'tenant-logos');
    chooseInTree('catalogue', 'm');
    expect(within(form()).queryByText(/is a folder, not a sub-bucket yet/)).toBeNull();
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(api.calls.some((call) => call.path.startsWith('/buckets/catalogue/subbuckets/'))).toBe(false);
  });

  it('keeps a folder at level 15 from being chosen, as a sub-bucket there is: a target is at most 14 levels deep', async () => {
    // The chain d1/…/d14 of sub-buckets; a folder g inside d13 (level 14) and f inside d14 (level 15).
    const chain = Array.from({ length: 14 }, (_, index) => `d${String(index + 1)}`);
    const pathAt = (depth: number) => chain.slice(0, depth).join('/');
    const api = withFolders({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15, unlimited: true }),
      'GET /buckets/catalogue/subbucket-pages': (call) => {
        const parent = call.query.get('parent') ?? '';
        const depth = parent === '' ? 0 : parent.split('/').length;
        const name = chain[depth];
        const prefix = call.query.get('prefix') ?? '';
        return json(200, {
          items:
            name === undefined || !name.startsWith(prefix) ? [] : [{ name, path: pathAt(depth + 1), created_at: SET_AT }],
        });
      },
      'GET /buckets/catalogue/objects': (call) => {
        const prefix = call.query.get('prefix') ?? '';
        const common =
          prefix === `${pathAt(13)}/`
            ? [`${pathAt(13)}/d14/`, `${pathAt(13)}/g/`]
            : prefix === `${pathAt(14)}/`
              ? [`${pathAt(14)}/f/`]
              : [];
        return json(200, { objects: [], common_prefixes: common, truncated: false, access_included: false });
      },
      [`PUT /buckets/catalogue/subbuckets/${encodeURIComponent(`${pathAt(13)}/g`)}`]: () =>
        json(200, { name: 'g', path: `${pathAt(13)}/g`, created_at: SET_AT }),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();
    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    chooseInTree('catalogue', 'catalogue');
    // Each level waited for by the DOM and opened by its toggle, which reads
    // it as choosing it does, without drawing the form again; the roles are
    // checked once, at the end. Three queries by role over the form and a
    // choice at each of 14 levels did not fit 5 s on a loaded machine: the
    // walk down took 660-835 ms then, 355-460 ms now, in one run on a
    // loaded Mac (PLAN BJ.9).
    const levelRow = (name: string): Promise<HTMLElement> =>
      waitFor(() => {
        const row = document
          .querySelector('[role="tree"][aria-label="Target sub-bucket in bucket catalogue"]')
          ?.querySelector(`[role="treeitem"][aria-label="${name}"] > .sbt-row`);
        expect(row).toBeInstanceOf(HTMLElement);
        return row as HTMLElement;
      });
    for (let depth = 1; depth <= 14; depth += 1) {
      const toggle = (await levelRow(chain[depth - 1] ?? '')).querySelector(':scope > .sbt-toggle');
      expect(toggle).toBeInstanceOf(HTMLElement);
      fireEvent.click(toggle as HTMLElement);
    }
    await levelRow('f');
    const tree = targetTree('catalogue');
    for (const name of chain) {
      expect(within(tree).getByRole('treeitem', { name })).toBeDefined();
    }
    // Level 14 itself may be chosen, and is.
    expect(within(tree).getByRole('treeitem', { name: 'd14' }).className).not.toContain('sbt-blocked');
    chooseInTree('catalogue', 'd14');
    const atD14 = `catalogue › ${chain.join(' › ')} › <item>/<GUID>.<ext>`;
    expect(whereTheCopiesGo()).toBe(atD14);

    const f = within(tree).getByRole('treeitem', { name: 'f' });
    const words = targetTooDeepWords(`${pathAt(14)}/f`, MAX_TARGET_SUB_BUCKET_DEPTH);
    expect(f.className).toContain('sbt-blocked');
    expect(f.querySelector(':scope > .sbt-row')?.getAttribute('title')).toBe(words);
    chooseInTree('catalogue', 'f');
    expect(within(form()).getByText(words, { selector: '.sbt-why' })).toBeDefined();
    expect(within(form()).queryByText(/is a folder, not a sub-bucket yet/)).toBeNull();
    expect(whereTheCopiesGo()).not.toContain(' f ');
    // The refused choice leaves the deep one made before it alone.
    expect(whereTheCopiesGo()).toBe(atD14);

    // At level 14 a folder is chosen as a sub-bucket there is, and made one when the rule is saved.
    const g = within(targetTree('catalogue')).getByRole('treeitem', { name: 'g' });
    expect(g.className).not.toContain('sbt-blocked');
    chooseInTree('catalogue', 'g');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(api.callsTo('PUT', `/buckets/catalogue/subbuckets/${encodeURIComponent(`${pathAt(13)}/g`)}`)).toHaveLength(1);
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent?.target_sub_bucket).toBe(`${pathAt(13)}/g`);
  });
});

describe("sub-buckets around a rule's item (PLAN Goal AQ, AQ.2)", () => {
  /** Albie's rule into catalogue/a, with north before the item and photos after it. */
  const AROUND: TransformRule = { ...ALBIE, target_sub_bucket: 'a', target_prefix: 'north', target_suffix: 'photos' };

  const AROUND_SENTENCE =
    'Files like 0231231.jpg in this bucket are copied to catalogue/a/north/023123/photos/<GUID>.jpg - the first 6 digits name the sub-bucket (made when missing), north before the item and photos after it are made when missing, the last digit is kept as metadata.';

  function field(label: string): HTMLInputElement {
    return within(form()).getByLabelText(label) as HTMLInputElement;
  }

  /** Opens a new rule of Albie's example into catalogue, the sub-bucket a chosen. */
  async function newRuleIntoA() {
    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.click(within(form()).getByRole('button', { name: ALBIES_EXAMPLE }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    chooseInTree('catalogue', 'catalogue');
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'a' });
    chooseInTree('catalogue', 'a');
  }

  it.each<[string, TransformRule, string]>([
    ['both', AROUND, AROUND_SENTENCE],
    [
      'a prefix of two levels alone',
      { ...ALBIE, target_prefix: 'inventory/north' },
      'Files like 0231231.jpg in this bucket are copied to catalogue/inventory/north/023123/<GUID>.jpg - the first 6 digits name the sub-bucket (made when missing), inventory/north before the item are made when missing, the last digit is kept as metadata.',
    ],
    [
      'a suffix alone',
      { ...ALBIE, target_suffix: 'photos' },
      'Files like 0231231.jpg in this bucket are copied to catalogue/023123/photos/<GUID>.jpg - the first 6 digits name the sub-bucket (made when missing), photos after the item is made when missing, the last digit is kept as metadata.',
    ],
    ['empty ones as none', { ...ALBIE, target_prefix: '', target_suffix: '' }, ALBIE_SENTENCE],
  ])('says them in the sentence of a rule: %s', (_, rule, sentence) => {
    expect(transformSentenceOf(rule)).toBe(sentence);
  });

  it('offers both fields below the tree once a target bucket is chosen, and checks each as it is typed', async () => {
    node([], { ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    expect(within(form()).queryByLabelText('Sub-buckets before the item')).toBeNull();
    fireEvent.click(within(form()).getByRole('button', { name: 'Cancel' }));
    await newRuleIntoA();
    // Below the tree, empty, and said to be made when missing on the first copy.
    const position = targetTree('catalogue').compareDocumentPosition(field('Sub-buckets before the item'));
    expect(position & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(field('Sub-buckets before the item').value).toBe('');
    expect(field('Sub-buckets after the item').value).toBe('');
    expect(form().textContent).toContain('Each of them is made when it is missing, on the first copy that goes there');
    expectEveryButtonHasATitle();

    for (const bad of ['North', 'north/', '/north', 'north//east', 'a.b', 'north-', 'a'.repeat(64)]) {
      typeIn('Sub-buckets before the item', bad);
      expect(field('Sub-buckets before the item').getAttribute('aria-invalid')).toBe('true');
      expect(form().textContent).toContain(TARGET_PREFIX_RULE);
    }
    typeIn('Sub-buckets before the item', 'north/east');
    expect(field('Sub-buckets before the item').hasAttribute('aria-invalid')).toBe(false);
    expect(form().textContent).not.toContain(TARGET_PREFIX_RULE);

    typeIn('Sub-buckets after the item', 'Photos');
    expect(field('Sub-buckets after the item').getAttribute('aria-invalid')).toBe('true');
    expect(form().textContent).toContain(TARGET_SUFFIX_RULE);
    typeIn('Sub-buckets after the item', 'photos/large');
    expect(field('Sub-buckets after the item').hasAttribute('aria-invalid')).toBe(false);
    expect(form().textContent).not.toContain(TARGET_SUFFIX_RULE);
  });

  it('leaves both out of the rule sent while they are empty, or only spaces', async () => {
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await newRuleIntoA();
    typeIn('Sub-buckets before the item', 'north');
    typeIn('Sub-buckets before the item', '');
    typeIn('Sub-buckets after the item', '   ');
    expect(whereTheCopiesGo()).toBe('catalogue › a › <item>/<GUID>.<ext>');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    await screen.findByText(TRANSFORMS_SAVED);
    const sent = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])[0];
    expect(sent).toBeDefined();
    expect(sent !== undefined && 'target_prefix' in sent).toBe(false);
    expect(sent !== undefined && 'target_suffix' in sent).toBe(false);
    expect(sent?.target_sub_bucket).toBe('a');
  });

  it('sends both once set, and shows them in the breadcrumb, the sentence and the list', async () => {
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await newRuleIntoA();
    typeIn('Sub-buckets before the item', 'north');
    expect(whereTheCopiesGo()).toBe('catalogue › a › north › <item> › <GUID>.<ext>');
    typeIn('Sub-buckets after the item', 'photos');
    expect(whereTheCopiesGo()).toBe('catalogue › a › north › <item> › photos › <GUID>.<ext>');
    expect(form().textContent).toContain(AROUND_SENTENCE);
    // Spaces around a field are not part of it.
    typeIn('Sub-buckets before the item', ' north ');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    await screen.findByText(TRANSFORMS_SAVED);
    const [put] = api.callsTo('PUT', '/buckets/photos/transformation-rules');
    expectSentAsAChange(put);
    const unlabelled: TransformRule = { ...AROUND };
    delete unlabelled.id;
    delete unlabelled.label;
    expect(bodyOf(put)).toEqual(body([unlabelled]));
    expect(rowOf('Rule 1').textContent).toContain(AROUND_SENTENCE);
  });

  it('fills both from a saved rule when it is edited, and sends them back, or leaves out one emptied', async () => {
    const api = node([AROUND], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    expect(rowOf('items').textContent).toContain(AROUND_SENTENCE);
    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'a' });
    expect(field('Sub-buckets before the item').value).toBe('north');
    expect(field('Sub-buckets after the item').value).toBe('photos');
    expect(whereTheCopiesGo()).toBe('catalogue › a › north › <item> › photos › <GUID>.<ext>');

    typeIn('Item: characters', '5');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual(body([{ ...AROUND, pattern: { ...ALBIE.pattern, item_length: 5 } }]));

    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    await within(targetTree('catalogue')).findByRole('treeitem', { name: 'a' });
    typeIn('Sub-buckets after the item', '');
    expect(whereTheCopiesGo()).toBe('catalogue › a › north › <item> › <GUID>.<ext>');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(2);
    });
    const second = sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[1])[0];
    expect(second?.target_prefix).toBe('north');
    expect(second !== undefined && 'target_suffix' in second).toBe(false);
  });

  it('holds the save back while a field is not a path of sub-buckets, and says why', async () => {
    const api = node([], { 'PUT /buckets/photos/transformation-rules': kept, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await newRuleIntoA();
    const save = () => {
      fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    };
    typeIn('Sub-buckets before the item', 'north/');
    save();
    expect((await within(form()).findByRole('alert')).textContent).toContain(TARGET_PREFIX_RULE);
    typeIn('Sub-buckets before the item', 'north');
    typeIn('Sub-buckets after the item', 'Photos/large');
    save();
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain(TARGET_SUFFIX_RULE);
    });
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(0);

    typeIn('Sub-buckets after the item', 'photos/large');
    save();
    await screen.findByText(TRANSFORMS_SAVED);
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(1);
  });

  it('says how long the deepest path is near the bound of 959 bytes, and over it, and leaves the decision to the API', async () => {
    // 'a' (1) + '/' + 14 names of 63 bytes (14 x 63 + 13) + '/' + the item (6): 904 bytes.
    const prefix = Array.from({ length: 14 }, () => 'p'.repeat(63)).join('/');
    const suffix = `${'s'.repeat(63)}/${'t'.repeat(63)}`;
    expect(deepestPathBytes({ ...ALBIE, target_sub_bucket: 'a', target_prefix: prefix })).toBe(904);
    expect(deepestPathBytes(ALBIE)).toBe(6);
    expect(deepestPathWords(896)).toBeUndefined();
    expect(deepestPathWords(904)).toBe(
      'The deepest sub-bucket a copy goes into has a path of 904 of the 959 bytes a path may have.',
    );
    expect(deepestPathWords(960)).toContain('more than the 959 a path may have: the API will refuse the rule');

    const api = node([], {
      'PUT /buckets/photos/transformation-rules': () =>
        refusedWith(400, 'InvalidArgument', 'Invalid argument', 'rule 0: the path of sub-buckets is longer than 959 bytes'),
      ...TREE_ROUTES,
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await newRuleIntoA();
    typeIn('Sub-buckets before the item', prefix);
    expect(form().textContent).toContain('The deepest sub-bucket a copy goes into has a path of 904 of the 959 bytes');
    typeIn('Sub-buckets after the item', suffix);
    const over = deepestPathWords(904 + 1 + suffix.length) ?? '';
    expect(over).toContain('the API will refuse the rule');
    expect(form().textContent).toContain(over);
    // A hint, not a check: the API is asked, and its refusal is said.
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain('rule 0: the path of sub-buckets is longer than 959 bytes');
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(1);
  });

  it.each<[string, () => Response, string, string]>([
    [
      '503 below metadata level 14',
      () =>
        refusedWith(
          503,
          'ServiceUnavailable',
          'Temporarily unavailable',
          "the cluster is at metadata level 13, sub-buckets around a transformation's item from 14",
        ),
      AROUND_NEEDS_LEVEL_14,
      'the cluster is at metadata level 13',
    ],
    [
      '400 SubBucketTooDeep',
      () => refusedWith(400, 'SubBucketTooDeep', 'Sub-bucket too deep', 'the deepest sub-bucket is at level 16 of 15'),
      AROUND_TOO_DEEP,
      'the deepest sub-bucket is at level 16 of 15',
    ],
  ])("says what a %s means for them, with the server's words, and keeps the form", async (_, answer, words, detail) => {
    node([], { 'PUT /buckets/photos/transformation-rules': answer, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await newRuleIntoA();
    typeIn('Sub-buckets before the item', 'north');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain(words);
    expect(alert.textContent).toContain(detail);
    expect(field('Sub-buckets before the item').value).toBe('north');
  });

  it.each<[string, () => Response]>([
    ['without a detail', () => refusal(503, 'ServiceUnavailable', 'Temporarily unavailable')],
    [
      'with a detail that names no level',
      () => refusedWith(503, 'ServiceUnavailable', 'Temporarily unavailable', 'the metadata group has no leader'),
    ],
  ])('says nothing of the metadata level for another 503, %s', async (_, answer) => {
    node([], { 'PUT /buckets/photos/transformation-rules': answer, ...TREE_ROUTES });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await newRuleIntoA();
    typeIn('Sub-buckets before the item', 'north');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).not.toContain(AROUND_NEEDS_LEVEL_14);
    expect(alert.textContent).not.toContain('metadata level 14');
    expect(field('Sub-buckets before the item').value).toBe('north');
  });

  it.each<[string, { status: number; detail?: string }, boolean]>([
    ['the level, as the API says it', { status: 503, detail: "the cluster is at metadata level 13, sub-buckets around a transformation's item from 14" }, true],
    ['no detail', { status: 503 }, false],
    ['another reason', { status: 503, detail: 'the metadata group has no leader' }, false],
    ['the words without a level', { status: 503, detail: 'the metadata level is not known' }, false],
    ['another status', { status: 500, detail: 'the cluster is at metadata level 13' }, false],
  ])('tells a refusal for the metadata level from another 503: %s', (_, problem, want) => {
    expect(namesMetadataLevel(problem)).toBe(want);
  });

  it('says so when an older node saved a rule without its sub-buckets around the item', async () => {
    const api = node([], {
      'PUT /buckets/photos/transformation-rules': (call) => {
        const sent = bodyOf(call) as { rules: TransformRuleV2[] };
        return json(200, {
          version: 1,
          rules: sent.rules.map((rule, index) => {
            const { prefix: before, suffix: after, ...target } = rule.target;
            void before;
            void after;
            return { ...rule, target, id: rule.id ?? String(index).padStart(32, 'c') };
          }),
          owner: { user: 'bob', via: 'console' },
          set_at: SET_AT,
        });
      },
      ...TREE_ROUTES,
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();

    await newRuleIntoA();
    typeIn('Sub-buckets before the item', 'north');
    typeIn('Sub-buckets after the item', 'photos');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(
      ignoredAroundWords([{ name: 'Rule 1', sent: 'north before the item and photos after it' }]),
    );
    expect(screen.queryByText(TRANSFORMS_SAVED)).toBeNull();
    expect(screen.queryByRole('form', { name: /name transformation$/ })).toBeNull();
    expect(rowOf('Rule 1').textContent).toContain('catalogue/a/023123/<GUID>.jpg');
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(1);
  });

  it("shows the server's target key when a name is tried, with the sub-buckets around the item", async () => {
    node([AROUND], {
      'POST /buckets/photos/transformation-rules/test': () =>
        json(200, {
          results: [
            {
              rule_id: ALBIE_ID,
              label: 'items',
              target_bucket: 'catalogue',
              target_sub_bucket: 'a',
              target_prefix: 'north',
              target_suffix: 'photos',
              matched: true,
              item: '023123',
              sequence: '1',
              extension: 'jpg',
              target_key: 'a/north/023123/photos/00000000-0000-8000-8000-000000000000.jpg',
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
      'items: copied to catalogue/a/north/023123/photos/00000000-0000-8000-8000-000000000000.jpg - item 023123, sequence 1, extension jpg',
    );
  });
});

describe('the name and target builder (PLAN AS.14, ADR-0049)', () => {
  const BUILT_ID = 'd'.repeat(32);

  /** A rule of version 4 as the API answers it: the sub-bucket is the item, numbered copies, nested ones left out. */
  const BUILT: TransformRuleV2 = {
    id: BUILT_ID,
    label: 'numbered',
    enabled: true,
    scope: { prefix: 'items/', exclude_nested: true },
    name: { parts: [{ rest: true, class: 'any', role: 'ignore' }], extension: 'optional', item_from: 'folder' },
    target: { bucket: 'catalogue', template: '{item}/{item}_{n:4}.{ext}' },
    numbered: true,
  };

  /** A node whose rules are answered as given, of every version, with the trees and the folders of its buckets. */
  function builderNode(rules: TransformRuleV2[], more: Record<string, Handler> = {}) {
    return node([], {
      'GET /buckets/photos/transformation-rules': () =>
        json(200, rules.length === 0 ? { version: 1, rules: [] } : { version: 4, rules, owner: OWNER, set_at: SET_AT }),
      'PUT /buckets/photos/transformation-rules': kept,
      'GET /buckets/photos/subbucket-pages': subBucketPages('photos'),
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/catalogue/objects': () =>
        json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
      ...TREE_ROUTES,
      ...more,
    });
  }

  /** Opens a new rule, with catalogue as its target. */
  async function newRuleIntoCatalogue() {
    render(<TransformationsSection bucket="photos" />);
    unfold();
    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    fireEvent.change(await within(form()).findByRole('combobox', { name: 'Target bucket' }), {
      target: { value: 'catalogue' },
    });
    await within(form()).findByRole('tree', { name: 'Target sub-bucket in bucket catalogue' });
  }

  function partsList(): HTMLElement {
    return within(form()).getByRole('list', { name: 'Name parts' });
  }

  function partRows(): HTMLElement[] {
    return within(partsList()).getAllByRole('listitem');
  }

  function choose(name: string, value: string) {
    fireEvent.change(within(form()).getByRole('combobox', { name }), { target: { value } });
  }

  function preview(): HTMLElement {
    return within(form()).getByRole('status', { name: 'Preview of the rule' });
  }

  it('turns the pattern into name parts, adds, moves and removes parts, and says where each is', async () => {
    const api = builderNode([]);
    await newRuleIntoCatalogue();
    expect(within(form()).queryByRole('list', { name: 'Name parts' })).toBeNull();
    typeIn('Then a sequence of digits', '1');

    // A pattern given parts starts from the same name: the item, then the sequence.
    fireEvent.click(within(form()).getByRole('radio', { name: 'Name parts' }));
    expect(partRows()).toHaveLength(2);
    expect((within(form()).getByRole('combobox', { name: 'Part 1: use as' }) as HTMLSelectElement).value).toBe('item');
    expect((within(form()).getByLabelText('Part 1: characters') as HTMLInputElement).value).toBe('6');
    expect((within(form()).getByRole('combobox', { name: 'Part 2: use as' }) as HTMLSelectElement).value).toBe('seq');
    expect(partRows()[0]?.textContent).toContain('the first 6 characters');
    expect(partRows()[1]?.textContent).toContain('characters 7 to 7');

    // Albie's "the last 3 characters are a sub-bucket": the item takes the rest, a part of 3 after it.
    choose('Part 1: length', 'rest');
    choose('Part 2: use as', 'sub');
    typeIn('Part 2: characters', '3');
    choose('Part 2: made of', 'alnum');
    expect(partRows()[0]?.textContent).toContain('the rest');
    expect(partRows()[1]?.textContent).toContain('the last 3 characters');

    fireEvent.click(within(form()).getByRole('button', { name: 'Add a part' }));
    expect(partRows()).toHaveLength(3);
    choose('Part 3: use as', 'literal');
    typeIn('Part 3: text', '_v');
    fireEvent.click(within(form()).getByRole('button', { name: 'Move part 3 up' }));
    expect((within(form()).getByRole('combobox', { name: 'Part 2: use as' }) as HTMLSelectElement).value).toBe(
      'literal',
    );
    expect(partRows()[2]?.textContent).toContain('the last 3 characters');
    fireEvent.click(within(form()).getByRole('button', { name: 'Remove part 2' }));
    expect(partRows()).toHaveLength(2);
    expect(
      (within(form()).getByRole('button', { name: 'Move part 1 up' }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expectEveryButtonHasATitle();

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const [put] = api.callsTo('PUT', '/buckets/photos/transformation-rules');
    expectSentAsAChange(put);
    expect(bodyOf(put)).toEqual({
      rules: [
        {
          enabled: true,
          scope: {},
          name: {
            parts: [
              { rest: true, class: 'digits', role: 'item' },
              { length: 3, class: 'alnum', role: 'sub' },
            ],
            extension: 'required',
          },
          target: { bucket: 'catalogue' },
        },
      ],
    });
  });

  it('offers no more than 12 parts, and never fewer than one', async () => {
    builderNode([]);
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('radio', { name: 'Name parts' }));
    expect((within(form()).getByRole('button', { name: 'Remove part 1' }) as HTMLButtonElement).disabled).toBe(true);
    const add = within(form()).getByRole('button', { name: 'Add a part' }) as HTMLButtonElement;
    while (!add.disabled) {
      fireEvent.click(add);
    }
    expect(partRows()).toHaveLength(12);
    fireEvent.click(within(form()).getByRole('button', { name: 'Remove part 12' }));
    expect(add.disabled).toBe(false);
  });

  it.each<[string, Record<string, unknown>]>([
    [
      FIRST_SIX_THE_ITEM,
      {
        parts: [
          { length: 6, class: 'digits', role: 'item' },
          { rest: true, class: 'any', role: 'ignore' },
        ],
        extension: 'required',
      },
    ],
    [
      LAST_THREE_IGNORED,
      {
        parts: [
          { rest: true, class: 'alnum', role: 'item' },
          { length: 3, class: 'any', role: 'ignore' },
        ],
        extension: 'required',
      },
    ],
  ])('sends the preset "%s" as name parts, without a template', async (preset, name) => {
    const api = builderNode([]);
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('button', { name: preset }));
    expect((within(form()).getByRole('radio', { name: 'Name parts' }) as HTMLInputElement).checked).toBe(true);
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual({
      rules: [{ enabled: true, scope: {}, name, target: { bucket: 'catalogue' } }],
    });
  });

  it('sends a sub-bucket as the item, chosen from the tree of the bucket, nested ones left out, numbered copies', async () => {
    const api = builderNode([]);
    await newRuleIntoCatalogue();
    typeIn('Label (optional)', 'numbered');
    fireEvent.click(within(form()).getByRole('button', { name: FOLDER_ITEM_NUMBERED }));
    expect((within(form()).getByRole('radio', { name: 'The sub-bucket the object is in' }) as HTMLInputElement).checked).toBe(
      true,
    );
    expect((within(form()).getByLabelText('Target template (optional)') as HTMLInputElement).value).toBe(
      '{item}/{item}_{n:4}.{ext}',
    );
    // The breadcrumb ends with the template's steps.
    expect(whereTheCopiesGo()).toBe('catalogue › {item} › {item}_{n:4}.{ext}');

    // Where: a sub-bucket of photos, from its tree; the root is the whole bucket.
    fireEvent.click(within(form()).getByRole('radio', { name: 'A sub-bucket' }));
    const source = within(form()).getByRole('tree', { name: 'Where in bucket photos the rule looks' });
    const root = within(source).getByRole('treeitem', { name: 'photos' });
    expect(root.getAttribute('aria-selected')).toBe('true');
    const rowOfSource = (name: string) => {
      const row = within(source).getByRole('treeitem', { name }).querySelector(':scope > .sbt-row');
      if (row === null) {
        throw new Error(`no row for ${name}`);
      }
      fireEvent.click(row);
    };
    rowOfSource('photos');
    await within(source).findByRole('treeitem', { name: 'items' });
    rowOfSource('items');
    const nested = within(form()).getByRole('switch', { name: 'Include nested sub-buckets' }) as HTMLInputElement;
    expect(nested.checked).toBe(true);
    fireEvent.click(nested);
    expect(form().textContent).toContain('Only the objects directly in the place chosen');
    expect(form().textContent).toContain('it is kept only once every node runs release 0.13.0 or later');

    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    const [put] = api.callsTo('PUT', '/buckets/photos/transformation-rules');
    const { id, numbered, ...sent } = BUILT;
    void id;
    void numbered;
    expect(bodyOf(put)).toEqual({ rules: [sent] });
    // The list says the rule numbers its copies, as the API answers it.
    const row = rowOf('numbered');
    expect(row.textContent).toContain('Numbered 1..N');
    expect(row.textContent).toContain(
      "Files in items/, not in sub-buckets below it, whose names are the rest (any characters), ignored; and an extension or none are copied to catalogue/{item}/{item}_{n:4}.{ext} - the item is the sub-bucket the object is in, each item's copies are numbered from 1.",
    );
  });

  it('puts a placeholder where the cursor is, a chip each for the sub-bucket parts, and a padded number', async () => {
    builderNode([]);
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('button', { name: LAST_THREE_A_SUB_BUCKET }));
    const template = within(form()).getByLabelText('Target template (optional)') as HTMLInputElement;
    expect(template.value).toBe('{sub1}/{item}/{uuid}.{ext}');
    const chips = within(form()).getByRole('group', { name: 'Placeholders' });
    expect(within(chips).getAllByRole('button').map((chip) => chip.textContent)).toEqual([
      '{item}',
      '{seq}',
      '{sub1}',
      '{n}',
      '{uuid}',
      '.{ext}',
      '/',
    ]);

    fireEvent.change(template, { target: { value: '' } });
    fireEvent.click(within(chips).getByRole('button', { name: 'Insert {sub1}' }));
    fireEvent.click(within(chips).getByRole('button', { name: 'Insert /' }));
    fireEvent.click(within(chips).getByRole('button', { name: 'Insert {item}' }));
    expect(template.value).toBe('{sub1}/{item}');
    // In the middle: where the cursor is.
    template.setSelectionRange(6, 6);
    fireEvent.click(within(chips).getByRole('button', { name: 'Insert {seq}' }));
    expect(template.value).toBe('{sub1}{seq}/{item}');

    fireEvent.change(template, { target: { value: '{item}/{item}_' } });
    typeIn('Digits of a padded number', '3');
    fireEvent.click(within(form()).getByRole('button', { name: 'Insert {n:3}' }));
    expect(template.value).toBe('{item}/{item}_{n:3}');
    typeIn('Digits of a padded number', '0');
    expect((within(form()).getByRole('button', { name: 'Insert a padded number' }) as HTMLButtonElement).disabled).toBe(
      true,
    );
    expectEveryButtonHasATitle();
  });

  it('previews a sample name with the draft, a moment after the last change, and shows what the API says', async () => {
    const api = builderNode([], {
      'POST /buckets/photos/transformation-rules/test': (call) => {
        const asked = bodyOf(call) as { name: string };
        return json(200, {
          results: [
            {
              target_bucket: 'catalogue',
              target_template: '{sub1}/{item}/{uuid}.{ext}',
              numbered: false,
              matched: true,
              item: asked.name.slice(0, -7),
              sequence: '',
              extension: 'jpg',
              subs: ['nth'],
              target_key: `nth/${asked.name.slice(0, -7)}/00000000-0000-8000-8000-000000000000.jpg`,
              warnings: asked.name.startsWith('aux') ? ['windows_reserved'] : undefined,
            },
          ],
        });
      },
    });
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('button', { name: LAST_THREE_A_SUB_BUCKET }));
    expect(api.callsTo('POST', '/buckets/photos/transformation-rules/test')).toHaveLength(0);

    // Typed a key at a time: the API is asked once, with the name as it ends.
    typeIn('Sample object name', 'c');
    typeIn('Sample object name', 'chair');
    typeIn('Sample object name', 'chairnth.jpg');
    const facts = await within(preview()).findByLabelText('What the rule makes of chairnth.jpg', undefined, {
      timeout: 2000,
    });
    expect(facts.textContent).toBe(
      'ItemchairSub-bucket 1nthExtensionjpgCopied tocatalogue/nth/chair/00000000-0000-8000-8000-000000000000.jpg',
    );
    const tries = api.callsTo('POST', '/buckets/photos/transformation-rules/test');
    expect(tries).toHaveLength(1);
    expectSentAsAChange(tries[0]);
    expect(bodyOf(tries[0])).toEqual({
      name: 'chairnth.jpg',
      rule: {
        enabled: true,
        scope: {},
        name: {
          parts: [
            { rest: true, class: 'alnum', role: 'item' },
            { length: 3, class: 'alnum', role: 'sub' },
          ],
          extension: 'required',
        },
        target: { bucket: 'catalogue', template: '{sub1}/{item}/{uuid}.{ext}' },
      },
    });
    expect(preview().textContent).toContain('Each copy is given its own UUID in place of the zeros.');

    // A change of the draft asks again: the answer of the draft before is not shown as this one's.
    typeIn('Sample object name', 'auxnth.jpg');
    // Said while asked, but outside the live region: only what is answered is announced.
    expect(within(form()).getByText('Trying auxnth.jpg…')).toBeDefined();
    expect(preview().textContent).not.toContain('Trying');
    const warnings = await within(preview()).findByRole('list', { name: 'Warnings' }, { timeout: 2000 });
    expect(warnings.textContent).toBe(`Warning: ${warningOf('windows_reserved')}.`);
    expect(api.callsTo('POST', '/buckets/photos/transformation-rules/test')).toHaveLength(2);
  });

  it('previews before a target is chosen, with the bucket standing in for it, and says why a name is not copied', async () => {
    const api = builderNode([], {
      'POST /buckets/photos/transformation-rules/test': () =>
        json(200, {
          results: [{ target_bucket: 'photos', numbered: false, matched: false, reason: 'scope' }],
        }),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();
    fireEvent.click(await screen.findByRole('button', { name: 'Add rule' }));
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    typeIn('Sample object name', 'items/chairs/deep/1.jpg');
    expect(await within(preview()).findByText(/is not copied/, undefined, { timeout: 2000 })).toBeDefined();
    expect(preview().textContent).toBe(`items/chairs/deep/1.jpg is not copied: ${missReasonOf('scope')}.`);
    const [tried] = api.callsTo('POST', '/buckets/photos/transformation-rules/test');
    expect((bodyOf(tried) as { rule: TransformRuleV2 }).rule.target).toEqual({ bucket: 'photos' });
    // A legacy draft is tried as a pattern.
    expect((bodyOf(tried) as { rule: TransformRuleV2 }).rule.pattern).toEqual({
      item_length: 6,
      item_class: 'digits',
      sequence_length: 0,
      extension: 'required',
    });
  });

  it('says in the preview what the API refuses in the draft, and that a rule numbers its copies', async () => {
    let refuse = true;
    builderNode([], {
      'POST /buckets/photos/transformation-rules/test': () =>
        refuse
          ? refusedWith(400, 'InvalidArgument', 'Invalid argument', 'the file name holds {uuid}, or {n} with {item}')
          : json(200, {
              results: [
                {
                  target_bucket: 'catalogue',
                  numbered: true,
                  number: 0,
                  matched: true,
                  item: 'chair01',
                  sequence: '',
                  extension: 'jpg',
                  target_key: 'chair01/chair01_0000.jpg',
                },
              ],
            }),
    });
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('button', { name: FOLDER_ITEM_NUMBERED }));
    typeIn('Target template (optional)', '{item}/photo.{ext}');
    typeIn('Sample object name', 'chair01/a.jpg');
    expect(
      await within(preview()).findByText(
        'The rule cannot be kept as it is: the file name holds {uuid}, or {n} with {item}',
        undefined,
        { timeout: 2000 },
      ),
    ).toBeDefined();
    // Not an alert: the draft is being typed.
    expect(within(form()).queryByRole('alert')).toBeNull();
    // A refusal of the draft changes only with the draft: nothing to try again.
    expect(within(form()).queryByRole('button', { name: 'Try again' })).toBeNull();

    refuse = false;
    typeIn('Target template (optional)', '{item}/{item}_{n:4}.{ext}');
    expect(await within(preview()).findByText('Numbered 1..N', undefined, { timeout: 2000 })).toBeDefined();
    expect(preview().textContent).toContain('catalogue/chair01/chair01_0000.jpg');
  });

  it('starts every preset afresh: what a preset before set is not kept behind the next', async () => {
    const api = builderNode([]);
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('button', { name: FOLDER_ITEM_NUMBERED }));
    fireEvent.click(within(form()).getByRole('radio', { name: 'A folder' }));
    typeIn('Folder', 'incoming/');
    fireEvent.click(within(form()).getByRole('switch', { name: 'Include nested sub-buckets' }));
    typeIn('Sub-buckets before the item', 'north');
    typeIn('Sub-buckets after the item', 'photos');

    fireEvent.click(within(form()).getByRole('button', { name: ALBIES_EXAMPLE }));
    expect((within(form()).getByRole('radio', { name: 'Whole bucket' }) as HTMLInputElement).checked).toBe(true);
    expect((within(form()).getByLabelText('Target template (optional)') as HTMLInputElement).value).toBe('');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await screen.findByText(TRANSFORMS_SAVED);
    // A rule of a pattern, and nothing more: legacy() fails on a template or exclude_nested.
    expect(sentRules(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual([
      {
        enabled: true,
        pattern: { item_length: 6, item_class: 'digits', sequence_length: 1, extension: 'required' },
        target_bucket: 'catalogue',
      },
    ]);
  });

  it('shows the latest answer of the preview, and gives up the request before it', async () => {
    builderNode([], {
      'POST /buckets/photos/transformation-rules/test': (call) => {
        const asked = bodyOf(call) as { name: string };
        const stem = asked.name.replace(/\.jpg$/, '');
        return json(200, {
          results: [
            {
              target_bucket: 'catalogue',
              numbered: false,
              matched: true,
              item: stem,
              sequence: '',
              extension: 'jpg',
              target_key: `${stem}/00000000-0000-8000-8000-000000000000.jpg`,
            },
          ],
        });
      },
    });
    // The first request to /test is held until it is let go; its signal is kept.
    let releaseFirst: (() => void) | undefined;
    let firstSignal: AbortSignal | undefined;
    const inner = globalThis.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (new URL(request.url).pathname.endsWith('/transformation-rules/test') && firstSignal === undefined) {
        firstSignal = request.signal;
        await new Promise<void>((resolve) => {
          releaseFirst = resolve;
        });
      }
      return inner(request);
    });
    await newRuleIntoCatalogue();
    typeIn('Sample object name', 'first.jpg');
    await waitFor(
      () => {
        expect(firstSignal).toBeDefined();
      },
      { timeout: 2000 },
    );
    typeIn('Sample object name', 'second.jpg');
    const facts = await within(preview()).findByLabelText('What the rule makes of second.jpg', undefined, {
      timeout: 2000,
    });
    expect(facts.textContent).toContain('Itemsecond');
    expect(firstSignal?.aborted).toBe(true);

    // The first answer, let go at last, is not shown in place of the second.
    releaseFirst?.();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(preview().textContent).toContain('Itemsecond');
    expect(preview().textContent).not.toContain('first');
  });

  it('offers Try again under a preview that failed for another reason than the draft, and asks again', async () => {
    let fail = true;
    const api = builderNode([], {
      'POST /buckets/photos/transformation-rules/test': () =>
        fail
          ? refusedWith(503, 'ServiceUnavailable', 'Service unavailable', 'the metadata group has no leader')
          : json(200, { results: [{ target_bucket: 'catalogue', numbered: false, matched: false, reason: 'pattern' }] }),
    });
    await newRuleIntoCatalogue();
    typeIn('Sample object name', 'readme.txt');
    expect(
      await within(preview()).findByText('The preview could not be made: the metadata group has no leader', undefined, {
        timeout: 2000,
      }),
    ).toBeDefined();
    fail = false;
    fireEvent.click(within(form()).getByRole('button', { name: 'Try again' }));
    expect(await within(preview()).findByText(/readme.txt is not copied/)).toBeDefined();
    expect(api.callsTo('POST', '/buckets/photos/transformation-rules/test')).toHaveLength(2);
    expect(within(form()).queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  it('keeps the keyboard on the row moved, and on the next row or Add a part after a removal', async () => {
    builderNode([]);
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('radio', { name: 'Name parts' }));
    const add = within(form()).getByRole('button', { name: 'Add a part' });
    fireEvent.click(add);
    fireEvent.click(add);
    choose('Part 3: use as', 'literal');

    fireEvent.click(within(form()).getByRole('button', { name: 'Move part 3 up' }));
    expect(document.activeElement).toBe(within(form()).getByRole('button', { name: 'Move part 2 up' }));
    // At the top, Up is not there to take it: Down does.
    fireEvent.click(within(form()).getByRole('button', { name: 'Move part 2 up' }));
    expect(document.activeElement).toBe(within(form()).getByRole('button', { name: 'Move part 1 down' }));
    expect((within(form()).getByRole('combobox', { name: 'Part 1: use as' }) as HTMLSelectElement).value).toBe(
      'literal',
    );

    fireEvent.click(within(form()).getByRole('button', { name: 'Remove part 1' }));
    expect(document.activeElement).toBe(within(form()).getByRole('combobox', { name: 'Part 1: use as' }));
    fireEvent.click(within(form()).getByRole('button', { name: 'Remove part 2' }));
    expect(document.activeElement).toBe(within(form()).getByRole('button', { name: 'Add a part' }));
  });

  it('says the rule of a number under the field while it is not one', async () => {
    builderNode([]);
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('radio', { name: 'Name parts' }));
    const described = (control: HTMLElement) =>
      (control.getAttribute('aria-describedby') ?? '')
        .split(' ')
        .map((id) => document.getElementById(id)?.textContent ?? '')
        .join(' ');
    const characters = within(form()).getByLabelText('Part 1: characters');
    expect(described(characters)).not.toContain(PART_LENGTH_RULE);
    typeIn('Part 1: characters', '256');
    expect(characters.getAttribute('aria-invalid')).toBe('true');
    expect(described(characters)).toContain(PART_LENGTH_RULE);

    const width = within(form()).getByLabelText('Digits of a padded number');
    expect(described(width)).not.toContain(NUMBER_WIDTH_RULE);
    typeIn('Digits of a padded number', '0');
    expect(described(width)).toContain(NUMBER_WIDTH_RULE);
  });

  it('asks nothing while a part has no number, and says so', async () => {
    const api = builderNode([]);
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('radio', { name: 'Name parts' }));
    typeIn('Part 1: characters', '');
    typeIn('Sample object name', '023123.jpg');
    expect(preview().textContent).toContain('The preview waits until every number of the name is one.');
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    await waitFor(() => {
      expect(within(form()).getByRole('alert').textContent).toContain('A part has a whole number of characters');
    });
    expect(api.callsTo('POST', '/buckets/photos/transformation-rules/test')).toHaveLength(0);
    expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(0);
  });

  it('edits a rule of version 4 in the builder, and sends it back without what is only answered', async () => {
    const api = builderNode([BUILT]);
    render(<TransformationsSection bucket="photos" />);
    unfold();
    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('numbered')).getByRole('button', { name: 'Edit numbered' }));
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    expect((within(form()).getByRole('radio', { name: 'Name parts' }) as HTMLInputElement).checked).toBe(true);
    expect((within(form()).getByRole('radio', { name: 'The sub-bucket the object is in' }) as HTMLInputElement).checked).toBe(
      true,
    );
    expect((within(form()).getByRole('switch', { name: 'Include nested sub-buckets' }) as HTMLInputElement).checked).toBe(
      false,
    );
    expect((within(form()).getByLabelText('Folder') as HTMLInputElement).value).toBe('items/');
    expect(partRows()).toHaveLength(1);
    expect((within(form()).getByRole('combobox', { name: 'Part 1: length' }) as HTMLSelectElement).value).toBe('rest');

    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));
    await screen.findByText(TRANSFORMS_SAVED);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual({ rules: [forSending(BUILT)] });
  });

  it('keeps a rule of a pattern a pattern when it is switched, and gives it parts only when asked', async () => {
    const api = builderNode([v2(ALBIE)]);
    render(<TransformationsSection bucket="photos" />);
    unfold();
    await screen.findByRole('list', { name: 'Name transformations of bucket photos' });
    fireEvent.click(within(rowOf('items')).getByRole('switch', { name: 'items is on' }));
    await screen.findByText(/Turned items off/);
    expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual(
      body([{ ...ALBIE, enabled: false }]),
    );

    fireEvent.click(within(rowOf('items')).getByRole('button', { name: 'Edit items' }));
    await within(form()).findByRole('combobox', { name: 'Target bucket' });
    expect((within(form()).getByRole('radio', { name: 'A simple pattern' }) as HTMLInputElement).checked).toBe(true);
    fireEvent.click(within(form()).getByRole('radio', { name: 'Name parts' }));
    fireEvent.click(within(form()).getByRole('button', { name: 'Save changes' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(2);
    });
    const [sent] = (bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[1]) as { rules: TransformRuleV2[] })
      .rules;
    expect(sent?.pattern).toBeUndefined();
    expect(sent?.name).toEqual({
      parts: [
        { length: 6, class: 'digits', role: 'item' },
        { length: 1, class: 'digits', role: 'seq' },
      ],
      extension: 'required',
    });
    expect(sent?.id).toBe(ALBIE_ID);
  });

  it('says that every node must run 0.13.0 when a rule of version 4 is refused below metadata level 15', async () => {
    builderNode([], {
      'PUT /buckets/photos/transformation-rules': () =>
        refusedWith(
          503,
          'ServiceUnavailable',
          'Service unavailable',
          'the cluster is at metadata level 14, a name builder, a target template or nested sub-buckets left out from 15',
        ),
    });
    await newRuleIntoCatalogue();
    fireEvent.click(within(form()).getByRole('button', { name: FIRST_SIX_THE_ITEM }));
    fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
    const alert = await within(form()).findByRole('alert');
    expect(alert.textContent).toContain(BUILDER_NEEDS_LEVEL_15);
    expect(alert.textContent).toContain('every node to run release 0.13.0 or later');
    expect(alert.textContent).toContain('the cluster is at metadata level 14');
    // The form stays as it was typed.
    expect((within(form()).getByRole('radio', { name: 'Name parts' }) as HTMLInputElement).checked).toBe(true);
  });

  it('tries a name against the rules of every version, with their sub-buckets, numbers and warnings', async () => {
    const api = builderNode([BUILT], {
      'POST /buckets/photos/transformation-rules/test': () =>
        json(200, {
          results: [
            {
              rule_id: BUILT_ID,
              label: 'numbered',
              target_bucket: 'catalogue',
              numbered: true,
              number: 0,
              matched: true,
              item: 'aux',
              sequence: '',
              extension: 'jpg',
              subs: ['nth'],
              target_key: 'aux/aux_0000.jpg',
              warnings: ['windows_reserved', 'brand_new'],
            },
          ],
        }),
    });
    render(<TransformationsSection bucket="photos" />);
    unfold();
    const box = await screen.findByRole('form', { name: 'Try a name' });
    fireEvent.change(within(box).getByLabelText('File name or key'), { target: { value: 'items/aux/1.jpg' } });
    fireEvent.click(within(box).getByRole('button', { name: 'Try' }));
    const results = await screen.findByRole('list', { name: 'What the rules make of items/aux/1.jpg' });
    expect(within(results).getByRole('listitem').textContent).toBe(
      `numbered: copied to catalogue/aux/aux_0000.jpg - item aux, sub-bucket 1 nth, extension jpg, numbered from 1 for each item; warning: ${warningOf('windows_reserved')}; warning: brand_new`,
    );
    expect(bodyOf(api.callsTo('POST', '/buckets/photos/transformation-rules/test')[0])).toEqual({
      name: 'items/aux/1.jpg',
    });
  });
  describe('the preset of a sequence to ignore and text around the item (Albie, 2026-12-20, PLAN Goal AV)', () => {
    function guide(): HTMLElement {
      return within(form()).getByRole('group', { name: 'Sequence to ignore, and the text around the item' });
    }

    function templateValue(): string {
      return (within(form()).getByLabelText('Target template (optional)') as HTMLInputElement).value;
    }

    it("fills the form from Albie's example, holds the save until the text before the item is typed, and sends it", async () => {
      const api = builderNode([]);
      await newRuleIntoCatalogue();
      fireEvent.click(within(form()).getByRole('button', { name: SEQUENCE_THEN_ITEM }));
      expectEveryButtonHasATitle();
      expect((within(form()).getByRole('radio', { name: 'Name parts' }) as HTMLInputElement).checked).toBe(true);
      expect((within(guide()).getByLabelText('Characters of the sequence') as HTMLInputElement).value).toBe('3');
      expect((within(guide()).getByRole('checkbox', { name: /Begin with the item/ }) as HTMLInputElement).checked).toBe(true);
      expect(guide().textContent).toContain(GUIDE_BEFORE_NEEDED);
      // The template is not one yet: the preview waits for the text before the item.
      expect(preview().textContent).not.toContain('could not be made');

      // Nothing is sent while the text before the item is missing.
      fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
      expect((await within(form()).findByRole('alert')).textContent).toContain(GUIDE_BEFORE_NEEDED);
      expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(0);

      fireEvent.change(within(guide()).getByLabelText('Text before the item'), { target: { value: 'photos' } });
      expect(templateValue()).toBe('{item}/photos/{item}/{uuid}.{ext}');
      expect(guide().textContent).toContain(
        'For example cd269801124879.webp: 879 is ignored, cd269801124 is the item, copied to cd269801124/photos/cd269801124/<GUID>.webp.',
      );
      // The breadcrumb ends with the template's steps.
      expect(whereTheCopiesGo()).toBe('catalogue › {item} › photos › {item} › {uuid}.{ext}');

      fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
      await screen.findByText(TRANSFORMS_SAVED);
      expect(bodyOf(api.callsTo('PUT', '/buckets/photos/transformation-rules')[0])).toEqual({
        rules: [
          {
            enabled: true,
            scope: {},
            name: {
              parts: [
                { rest: true, class: 'alnum', role: 'item' },
                { length: 3, class: 'any', role: 'ignore' },
              ],
              extension: 'required',
            },
            target: { bucket: 'catalogue', template: '{item}/photos/{item}/{uuid}.{ext}' },
          },
        ],
      });
    });

    it('writes the length, the text after the item and the first step into the parts and the template', async () => {
      const api = builderNode([]);
      await newRuleIntoCatalogue();
      fireEvent.click(within(form()).getByRole('button', { name: SEQUENCE_THEN_ITEM }));
      fireEvent.change(within(guide()).getByLabelText('Characters of the sequence'), { target: { value: '4' } });
      fireEvent.change(within(guide()).getByLabelText('Text before the item'), { target: { value: 'north/{seq}' } });
      fireEvent.change(within(guide()).getByLabelText('Text after the item (optional)'), { target: { value: 'large' } });
      // Braces are the template's own: typed ones are left out.
      expect(templateValue()).toBe('{item}/north/seq/{item}/large/{uuid}.{ext}');
      expect((within(form()).getByLabelText('Part 2: characters') as HTMLInputElement).value).toBe('4');
      expect(guide().textContent).toContain('4879 is ignored, cd26980112 is the item');

      fireEvent.click(within(guide()).getByRole('checkbox', { name: /Begin with the item/ }));
      expect(templateValue()).toBe('north/seq/{item}/large/{uuid}.{ext}');

      fireEvent.change(within(guide()).getByLabelText('Text before the item'), { target: { value: 'North' } });
      expect(guide().textContent).toContain(GUIDE_TEXT_RULE);
      expect(within(guide()).getByLabelText('Text before the item').getAttribute('aria-invalid')).toBe('true');
      expect(within(guide()).getByLabelText('Text after the item (optional)').getAttribute('aria-invalid')).toBeNull();
      // A name Windows reserves is refused as the API refuses it.
      fireEvent.change(within(guide()).getByLabelText('Text before the item'), { target: { value: 'north/aux' } });
      expect(guide().textContent).toContain(GUIDE_TEXT_RULE);
      fireEvent.click(within(form()).getByRole('button', { name: 'Save rule' }));
      expect((await within(form()).findByRole('alert')).textContent).toContain(GUIDE_TEXT_RULE);
      expect(api.callsTo('PUT', '/buckets/photos/transformation-rules')).toHaveLength(0);

      fireEvent.change(within(guide()).getByLabelText('Characters of the sequence'), { target: { value: 'x' } });
      expect(guide().textContent).toContain(PART_LENGTH_RULE);
    });

    it('shows a saved rule of the preset with its fields, and puts them away once the template is another', async () => {
      const saved: TransformRuleV2 = {
        id: BUILT_ID,
        label: 'catalogue images',
        enabled: true,
        scope: {},
        name: {
          parts: [
            { rest: true, class: 'alnum', role: 'item' },
            { length: 3, class: 'any', role: 'ignore' },
          ],
          extension: 'required',
        },
        target: { bucket: 'catalogue', template: '{item}/photos/{item}/{uuid}.{ext}' },
      };
      builderNode([saved]);
      render(<TransformationsSection bucket="photos" />);
      unfold();
      fireEvent.click(await screen.findByRole('button', { name: 'Edit catalogue images' }));
      expect((within(guide()).getByLabelText('Text before the item') as HTMLInputElement).value).toBe('photos');
      expect((within(guide()).getByLabelText('Characters of the sequence') as HTMLInputElement).value).toBe('3');
      // Another extension rule puts the fields away; the extension required brings them back.
      fireEvent.change(within(form()).getByRole('combobox', { name: 'Extension' }), { target: { value: 'optional' } });
      expect(within(form()).queryByRole('group', { name: 'Sequence to ignore, and the text around the item' })).toBeNull();
      fireEvent.change(within(form()).getByRole('combobox', { name: 'Extension' }), { target: { value: 'required' } });
      expect(guide()).toBeDefined();
      typeIn('Target template (optional)', '{item}/{item}_{n:4}.{ext}');
      expect(within(form()).queryByRole('group', { name: 'Sequence to ignore, and the text around the item' })).toBeNull();
    });
  });
});

describe('the words of the builder', () => {
  it("reads the preset of a sequence to ignore back from its parts and template, and says Albie's example", () => {
    const item = { role: 'item' as const, sizing: 'rest' as const, class: 'alnum' as const, length: '' };
    const ignored = { role: 'ignore' as const, sizing: 'fixed' as const, class: 'any' as const, length: '3' };
    const parts = [item, ignored];
    const cases = [
      { length: '3', leading: true, before: 'photos', after: '' },
      { length: '3', leading: true, before: 'north/east', after: 'large' },
      { length: '3', leading: false, before: 'photos', after: '' },
      { length: '3', leading: false, before: '', after: 'large' },
      { length: '3', leading: true, before: '', after: '' },
    ];
    for (const one of cases) {
      expect(sequenceGuideOf(parts, sequenceGuideTemplate(one))).toEqual(one);
    }
    expect(sequenceGuideTemplate({ length: '3', leading: true, before: '', after: '' })).toBe('{item}//{item}/{uuid}.{ext}');
    expect(sequenceGuideOf(parts, '{item}/{item}_{n:4}.{ext}')).toBeUndefined();
    expect(sequenceGuideOf(parts, '{sub1}/{item}/{uuid}.{ext}')).toBeUndefined();
    expect(sequenceGuideOf([item, { ...ignored, class: 'digits' as const }], '{item}/{uuid}.{ext}')).toBeUndefined();
    expect(sequenceGuideOf([...parts, ignored], '{item}/{uuid}.{ext}')).toBeUndefined();
    expect(sequenceGuideExample({ length: '3', leading: true, before: 'photos', after: '' })).toBe(
      'cd269801124879.webp: 879 is ignored, cd269801124 is the item, copied to cd269801124/photos/cd269801124/<GUID>.webp',
    );
    expect(sequenceGuideExample({ length: '0', leading: true, before: 'photos', after: '' })).toBeUndefined();
    expect(sequenceGuideExample({ length: '14', leading: true, before: 'photos', after: '' })).toBeUndefined();
  });

  it('says a rule of version 4 in a sentence, and a rule of a pattern as before', () => {
    expect(ruleSentenceOf(v2(ALBIE))).toBe(ALBIE_SENTENCE);
    expect(
      ruleSentenceOf({
        enabled: true,
        scope: {},
        name: {
          parts: [
            { rest: true, class: 'alnum', role: 'item' },
            { length: 3, class: 'alnum', role: 'sub' },
            { role: 'literal', text: '_' },
            { length: 2, class: 'digits', role: 'seq' },
          ],
          extension: 'none',
        },
        target: { bucket: 'catalogue', sub_bucket: 'a', template: '{sub1}/{item}/{item}_{seq}_{uuid}' },
      }),
    ).toBe(
      'Files in this bucket whose names are the rest (letters and digits), the item; 3 letters and digits, sub-bucket 1 ({sub1}); the text _; 2 digits, the sequence; and no extension are copied to catalogue/a/{sub1}/{item}/{item}_{seq}_{uuid}.',
    );
    expect(ruleSentenceOf({ ...v2(ALBIE), scope: { exclude_nested: true } })).toBe(
      'Files in this bucket, not in its sub-buckets, whose names are 6 digits, the item; 1 digit, the sequence; and an extension are copied to catalogue/<item>/<GUID>.<ext>.',
    );
    expect(partsWords([{ length: 1, class: 'any', role: 'ignore' }])).toBe('1 character, ignored');
  });

  it('tells a rule of version 4 from a rule of a pattern, and maps a pattern to the form before', () => {
    expect(usesVersion4(v2(ALBIE))).toBe(false);
    expect(usesVersion4({ ...v2(ALBIE), target: { bucket: 'catalogue', template: '' } })).toBe(false);
    expect(usesVersion4({ ...v2(ALBIE), target: { bucket: 'catalogue', template: '{item}/{uuid}' } })).toBe(true);
    expect(usesVersion4({ ...v2(ALBIE), scope: { exclude_nested: true } })).toBe(true);
    expect(legacyOf(v2(SCANS))).toEqual(SCANS);
    expect(legacyOf({ ...v2(ALBIE), scope: { exclude_nested: true } })).toBeUndefined();
    expect(forSending({ ...v2(ALBIE), numbered: false })).toEqual(v2(ALBIE));
  });

  it('says where each part is, from the start before the rest and from the end after it', () => {
    const parts = partDraftsOf([
      { length: 2, class: 'digits', role: 'item' },
      { role: 'literal', text: '_' },
      { rest: true, class: 'any', role: 'ignore' },
      { length: 3, class: 'alnum', role: 'sub' },
      { length: 1, class: 'digits', role: 'seq' },
    ]);
    expect(parts.map((_, index) => placeOfPart(parts, index))).toEqual([
      'the first 2 characters',
      'characters 3 to 3',
      'the rest',
      '3 characters, 1 before the end',
      'the last character',
    ]);
  });

  it.each<[string, { status: number; detail?: string }, boolean]>([
    ['level 15', { status: 503, detail: 'the cluster is at metadata level 14, a name builder from 15' }, true],
    ['level 14', { status: 503, detail: "the cluster is at metadata level 13, sub-buckets around a transformation's item from 14" }, false],
    ['another 503', { status: 503, detail: 'from 15' }, false],
  ])('tells a refusal below metadata level 15: %s', (_, problem, want) => {
    expect(needsLevel15(problem)).toBe(want);
  });

  it('makes a padded number of 1 to 9 digits, and words a reason or warning it does not know as it is', () => {
    expect(paddedNumberOf('4')).toBe('{n:4}');
    expect(paddedNumberOf(' 9 ')).toBe('{n:9}');
    expect(paddedNumberOf('0')).toBeUndefined();
    expect(paddedNumberOf('10')).toBeUndefined();
    expect(missReasonOf('prefix')).toBe("the key is not under the rule's folder");
    expect(missReasonOf('toString')).toBe('toString');
    expect(warningOf('brand_new')).toBe('brand_new');
    expect(skipReasonOf('target_taken')).toBe("the numbered copy's name holds another object, which is never overwritten");
  });
});
