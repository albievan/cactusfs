import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { json, refusal, signedIn, type Call, type FakeApi } from '../test/fakeApi';
import { CHIP_TYPE, ComposerScreen } from './ComposerScreen';

// The policy composer (PLAN Goal Q), Albie's example first: auser may read,
// write and create sub-buckets in bucket1, and may never delete objects
// there - made by dragging, by picking and putting, and by a sentence;
// applied as a policy, a role and the role given to auser; checked by the
// node's own answers.

const BUCKET = 'arn:aws:s3:::{bucket}';
const OBJECT = 'arn:aws:s3:::{bucket}/{key}';

function action(name: string, template: string) {
  return {
    name,
    group: 'S3',
    description: `${name}.`,
    resources: [template],
    read: false,
    by_name_only: false,
    in_bucket_policy: true,
    anonymous: false,
    in_sub_bucket_policy: false,
  };
}

const CATALOGUE = {
  version: '2012-10-17',
  actions: [
    ...['s3:ListBucket', 's3:GetBucketLocation', 's3:ListBucketVersions', 's3:ListSubBuckets', 's3:GetSubBucketPolicy']
      .concat(['s3:PutSubBucket', 's3:DeleteSubBucket', 's3:GetBucketPolicy', 's3:PutBucketPolicy', 's3:DeleteBucketPolicy'])
      .map((name) => action(name, BUCKET)),
    ...['s3:GetObject', 's3:PutObject', 's3:AbortMultipartUpload', 's3:ListMultipartUploadParts', 's3:DeleteObject']
      .concat(['s3:DeleteObjectVersion', 's3:GetObjectTagging', 's3:PutObjectTagging', 's3:DeleteObjectTagging', 's3:GetObjectVersion'])
      .map((name) => action(name, OBJECT)),
  ],
  condition_keys: [],
  resources: [],
  limits: { max_bytes: 20480, max_statements: 64, max_values: 128, max_depth: 8 },
  bucket_policy_principals: { anyone: ['"*"'], user_arn_prefix: 'arn:aws:iam:::user/' },
};

const CREATED = '2026-12-01T00:00:00Z';

function user(name: string, roles: string[] = []) {
  return { name, groups: [], roles, disabled: false, has_password: true, created_at: CREATED };
}

function bucket(name: string) {
  return { name, created_at: CREATED };
}

/** The document Albie's rule comes to. */
const ALBIES_DOCUMENT = {
  Version: '2012-10-17',
  Statement: [
    {
      Sid: 'Rule1Allow1',
      Effect: 'Allow',
      Action: ['s3:GetObject', 's3:PutObject', 's3:AbortMultipartUpload', 's3:ListMultipartUploadParts'],
      Resource: ['arn:aws:s3:::bucket1/*'],
    },
    { Sid: 'Rule1Allow2', Effect: 'Allow', Action: ['s3:PutSubBucket'], Resource: ['arn:aws:s3:::bucket1'] },
    { Sid: 'Rule1Deny1', Effect: 'Deny', Action: ['s3:DeleteObject', 's3:DeleteObjectVersion'], Resource: ['arn:aws:s3:::bucket1/*'] },
  ],
};

const VALID = { valid: true, faults: [], truncated: false, statements: [] };

/** The node's answer to "Who may do this?": what the policy says of the action. */
function explained(call: Call) {
  const action = call.query.get('action') ?? '';
  const denied = action.startsWith('s3:Delete');
  return json(200, {
    subject: { kind: 'user', user: call.query.get('user') },
    request: { action, resource: 'arn:aws:s3:::bucket1' },
    authenticates: true,
    allowed: !denied,
    source: 'identity-policy',
    statements: [
      {
        source: 'identity-policy',
        effect: denied ? 'Deny' : 'Allow',
        readable: true,
        policy: 'auser-bucket1',
        sid: denied ? 'Rule1Deny1' : 'Rule1Allow1',
      },
    ],
    assumed: [],
    not_considered: [],
  });
}

function setUp(): FakeApi {
  return signedIn({
    'GET /policy-catalogue': () => json(200, CATALOGUE),
    'GET /users': () => json(200, [user('buser'), user('auser', ['read-only']), user('alluser')]),
    'GET /groups': () => json(200, [{ name: 'staff', roles: ['read-only'], created_at: CREATED }]),
    'GET /buckets': () => json(200, [bucket('bucket1'), bucket('bucket2'), bucket('bucket3')]),
    'POST /policy-validation': () => json(200, VALID),
    'POST /policies': (call) => json(201, { ...(JSON.parse(call.body) as object), built_in: false, created_at: CREATED }),
    'POST /roles': (call) => json(201, { ...(JSON.parse(call.body) as object), built_in: false, created_at: CREATED }),
    'GET /users/auser': () => json(200, user('auser', ['read-only'])),
    'PUT /users/auser': (call) => json(200, { ...user('auser'), ...(JSON.parse(call.body) as object) }),
    'PUT /policies/auser-bucket1': (call) =>
      json(200, { name: 'auser-bucket1', ...(JSON.parse(call.body) as object), built_in: false, created_at: CREATED }),
    'GET /access/explain': explained,
  });
}

/** A drag's data, as the browser carries it between a chip and a zone. */
function carrier() {
  const data = new Map<string, string>();
  return {
    setData: (type: string, value: string) => {
      data.set(type, value);
    },
    getData: (type: string) => data.get(type) ?? '',
    types: [CHIP_TYPE],
    effectAllowed: 'all',
    dropEffect: 'none',
  };
}

function drag(chip: HTMLElement, zone: HTMLElement) {
  const dataTransfer = carrier();
  fireEvent.dragStart(chip, { dataTransfer });
  fireEvent.dragOver(zone, { dataTransfer });
  fireEvent.drop(zone, { dataTransfer });
  fireEvent.dragEnd(chip, { dataTransfer });
}

async function chip(name: string) {
  return screen.findByRole('button', { name });
}

function zone(name: string) {
  return screen.getByRole('group', { name });
}

async function dragAlbiesRule() {
  drag(await chip('auser (user)'), zone('Who of rule 1'));
  drag(await chip('bucket1 (place)'), zone('Where of rule 1'));
  for (const ability of ['Read objects', 'Write objects', 'Create sub-buckets']) {
    drag(await chip(`${ability} (ability)`), zone('May of rule 1'));
  }
  drag(await chip('Delete objects (ability)'), zone('Never of rule 1'));
}

function planItems(): (string | null)[] {
  const plan = screen.getByText(/^Applying( this will)?:$/).parentElement as HTMLElement;
  return within(plan).getAllByRole('listitem').map((item) => item.textContent);
}

function shownDocument(): unknown {
  return JSON.parse(screen.getByLabelText('Policy for auser as JSON').textContent ?? '');
}

describe('the policy composer', () => {
  it("makes Albie's policy by dragging, applies it as a policy and a role given to auser, and checks it", async () => {
    const api = setUp();
    render(<ComposerScreen />);
    await dragAlbiesRule();

    const rule = screen.getByRole('article', { name: 'Rule 1' });
    expect(within(rule).getByText(/auser may read objects, write objects and create sub-buckets in bucket1/)).toBeTruthy();
    expect(within(rule).getByText(/may never delete objects there/)).toBeTruthy();
    expect(within(zone('Never of rule 1')).getByText(/Delete objects/)).toBeTruthy();
    expect(shownDocument()).toEqual(ALBIES_DOCUMENT);
    expect(screen.getByLabelText('Name of the policy and of its role')).toHaveProperty('value', 'auser-bucket1');

    // The node checks the document as it is composed, as the Policies screen does.
    await screen.findByText('The node finds no fault in the policy.');
    const checked = api.callsTo('POST', '/policy-validation').at(-1);
    expect(JSON.parse(checked?.body ?? '{}')).toEqual({ name: 'auser-bucket1', document: ALBIES_DOCUMENT });

    // Apply shows the plan first and changes nothing until it is confirmed.
    fireEvent.click(screen.getByRole('button', { name: /Apply…/ }));
    const plan = screen.getByText('Applying this will:').parentElement as HTMLElement;
    expect(within(plan).getAllByRole('listitem').map((item) => item.textContent)).toEqual([
      'Create the policy auser-bucket1 with the document shown',
      'Create the role auser-bucket1, which holds the policy auser-bucket1',
      'Give the user auser the role auser-bucket1, keeping the roles they have',
    ]);
    expect(api.callsTo('POST', '/policies')).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/Applied as the policy and role auser-bucket1/);
    expect(JSON.parse(api.callsTo('POST', '/policies')[0]?.body ?? '')).toEqual({
      name: 'auser-bucket1',
      document: ALBIES_DOCUMENT,
    });
    expect(JSON.parse(api.callsTo('POST', '/roles')[0]?.body ?? '')).toEqual({
      name: 'auser-bucket1',
      policies: ['auser-bucket1'],
    });
    expect(JSON.parse(api.callsTo('PUT', '/users/auser')[0]?.body ?? '')).toEqual({
      roles: ['read-only', 'auser-bucket1'],
      groups: [],
      disabled: false,
    });

    // Check it: the node's own answers, beside what the rule meant.
    fireEvent.click(screen.getByRole('button', { name: /Check it/ }));
    await screen.findByText('All 7 answers of the node are as the rules meant.');
    const asked = api.callsTo('GET', '/access/explain').map((call) => [
      call.query.get('user'),
      call.query.get('action'),
      call.query.get('bucket'),
      call.query.get('key'),
    ]);
    expect(asked).toEqual([
      ['auser', 's3:GetObject', 'bucket1', 'example-object'],
      ['auser', 's3:PutObject', 'bucket1', 'example-object'],
      ['auser', 's3:AbortMultipartUpload', 'bucket1', 'example-object'],
      ['auser', 's3:ListMultipartUploadParts', 'bucket1', 'example-object'],
      ['auser', 's3:PutSubBucket', 'bucket1', null],
      ['auser', 's3:DeleteObject', 'bucket1', 'example-object'],
      ['auser', 's3:DeleteObjectVersion', 'bucket1', 'example-object'],
    ]);
    expect(screen.getAllByText(/Deny of auser-bucket1 \(Rule1Deny1\)/)).toHaveLength(2);
  });

  it('puts a picked chip where a rule offers, without dragging, and takes it out again', async () => {
    setUp();
    render(<ComposerScreen />);
    const auser = await chip('auser (user)');
    fireEvent.click(auser);
    expect(auser.getAttribute('aria-pressed')).toBe('true');
    // Only the zone it fits offers it.
    expect(screen.queryByRole('button', { name: 'Put auser in Where of rule 1' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Put auser in Who of rule 1' }));
    expect(within(zone('Who of rule 1')).getByText(/auser/)).toBeTruthy();
    expect(auser.getAttribute('aria-pressed')).toBe('false');

    fireEvent.keyDown(await chip('Delete objects (ability)'), { key: 'Enter' });
    fireEvent.click(screen.getByRole('button', { name: 'Start a new rule with Delete objects' }));
    expect(within(zone('May of rule 2')).getByText(/Delete objects/)).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Take auser out of Who of rule 1' }));
    expect(within(zone('Who of rule 1')).queryByText(/auser/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: /Remove rule 2/ }));
    expect(screen.queryByRole('article', { name: 'Rule 2' })).toBeNull();
  });

  it('starts a new rule with a chip dropped on the new-rule zone, and ignores a drop that is not a chip', async () => {
    setUp();
    render(<ComposerScreen />);
    drag(await chip('bucket2 (place)'), zone('A new rule'));
    expect(within(zone('Where of rule 2')).getByText(/bucket2/)).toBeTruthy();

    const foreign = carrier();
    foreign.setData(CHIP_TYPE, '{"kind":"person","person":{"kind":"admin","name":"root"}}');
    fireEvent.drop(zone('Who of rule 1'), { dataTransfer: foreign });
    expect(within(zone('Who of rule 1')).queryByText(/root/)).toBeNull();

    // Well-formed, but not one of the trays: a user or bucket that is not there, a wildcard bucket.
    for (const chip of [
      { kind: 'person', person: { kind: 'user', name: 'mallory' } },
      { kind: 'place', place: { bucket: '*', prefix: '' } },
      { kind: 'place', place: { bucket: 'bucket1', prefix: 'secret/' } },
    ]) {
      const made = carrier();
      made.setData(CHIP_TYPE, JSON.stringify(chip));
      fireEvent.drop(zone(chip.kind === 'person' ? 'Who of rule 1' : 'Where of rule 1'), { dataTransfer: made });
    }
    expect(within(zone('Who of rule 1')).queryByText(/mallory/)).toBeNull();
    expect(within(zone('Where of rule 1')).queryByText(/\*|secret/)).toBeNull();
  });

  it("makes Albie's rule from his words, and the advice puts in what is missing with one press", async () => {
    setUp();
    render(<ComposerScreen />);
    await chip('auser (user)');
    fireEvent.change(screen.getByLabelText('In your own words: who, what and where'), {
      target: { value: 'auser can only read, write, create subbucket and not delete objects in bucket1' },
    });
    fireEvent.click(screen.getByRole('button', { name: /Make a rule/ }));
    await screen.findByText(/Made rule 1 from your words/);
    expect(shownDocument()).toEqual(ALBIES_DOCUMENT);

    const advice = screen.getByRole('list', { name: 'Advice on rule 1' });
    expect(within(advice).getByText(/Writing an object under a name that is taken replaces it/)).toBeTruthy();
    fireEvent.click(within(advice).getByRole('button', { name: 'Add List contents' }));
    expect(within(zone('May of rule 1')).getByText(/List contents/)).toBeTruthy();
    expect(within(screen.getByRole('list', { name: 'Advice on rule 1' })).queryByRole('button', { name: 'Add List contents' })).toBeNull();
  });

  it('says what it did not know in a sentence', async () => {
    setUp();
    render(<ComposerScreen />);
    await chip('auser (user)');
    fireEvent.change(screen.getByLabelText('In your own words: who, what and where'), {
      target: { value: 'auser can read in bucket9' },
    });
    fireEvent.click(screen.getByRole('button', { name: /Make a rule/ }));
    await screen.findByText(/No rule was made: These words were not understood: bucket9/);
  });

  it('does not apply what the node finds a fault in, nor a rule that lacks a place', async () => {
    const api = setUp();
    api.on({
      'POST /policy-validation': () =>
        json(200, {
          valid: false,
          faults: [{ pointer: '/Statement/0/Action/0', statement: 0, reason: 'policy: an action the node does not know' }],
          truncated: false,
          statements: [],
        }),
    });
    render(<ComposerScreen />);
    drag(await chip('auser (user)'), zone('Who of rule 1'));
    drag(await chip('Read objects (ability)'), zone('May of rule 1'));
    expect(screen.getByText(/Where does it hold\?/)).toBeTruthy();
    expect(screen.getByRole('button', { name: /Apply…/ })).toHaveProperty('disabled', true);
    expect(api.callsTo('POST', '/policy-validation')).toHaveLength(0);

    drag(await chip('bucket1 (place)'), zone('Where of rule 1'));
    await screen.findByText(/policy: an action the node does not know/);
    expect(screen.getByRole('button', { name: /Apply…/ })).toHaveProperty('disabled', true);
  });

  it('stops at the first refusal and says what was done', async () => {
    const api = setUp();
    api.on({ 'POST /roles': () => refusal(409, 'EntityAlreadyExists', 'The role exists already') });
    render(<ComposerScreen />);
    await dragAlbiesRule();
    await screen.findByText('The node finds no fault in the policy.');
    fireEvent.click(screen.getByRole('button', { name: /Apply…/ }));
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/refused; nothing after it was done/);
    expect(screen.getByText(/Create the policy auser-bucket1 with the document shown - done/)).toBeTruthy();
    expect(api.callsTo('PUT', '/users/auser')).toHaveLength(0);
    await waitFor(() => {
      expect(screen.getByText(/The role exists already/)).toBeTruthy();
    });

    // Once what stopped it is put right, it goes on from where it stopped: the policy is there.
    api.on({ 'POST /roles': (call) => json(201, { ...(JSON.parse(call.body) as object), built_in: false, created_at: CREATED }) });
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    fireEvent.click(screen.getByRole('button', { name: /Apply again…/ }));
    expect(planItems()).toEqual([
      'Change the policy auser-bucket1 to the document shown',
      'Create the role auser-bucket1, which holds the policy auser-bucket1',
      'Give the user auser the role auser-bucket1, keeping the roles they have',
    ]);
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/Applied as the policy and role auser-bucket1/);
    expect(api.callsTo('POST', '/policies')).toHaveLength(1);
    expect(api.callsTo('PUT', '/policies/auser-bucket1')).toHaveLength(1);
    expect(api.callsTo('PUT', '/users/auser')).toHaveLength(1);
  });

  it('changes the applied policy when the rule changes, and takes the role from anyone who left Who', async () => {
    const api = setUp();
    api.on({
      'GET /users/buser': () => json(200, user('buser', ['auser-bucket1', 'read-only'])),
      'PUT /users/buser': (call) => json(200, { ...user('buser'), ...(JSON.parse(call.body) as object) }),
    });
    render(<ComposerScreen />);
    await dragAlbiesRule();
    drag(await chip('buser (user)'), zone('Who of rule 1'));
    await screen.findByText('The node finds no fault in the policy.');
    fireEvent.click(screen.getByRole('button', { name: /Apply…/ }));
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/Applied as the policy and role auser-buser-bucket1/);

    // buser leaves Who: the same policy is changed, and buser loses its role and keeps the others.
    api.on({ 'GET /users/buser': () => json(200, user('buser', ['auser-buser-bucket1', 'read-only'])) });
    fireEvent.click(screen.getByRole('button', { name: 'Take buser out of Who of rule 1' }));
    expect(screen.getByLabelText('Name of the policy and of its role')).toHaveProperty('value', 'auser-buser-bucket1');
    expect(screen.getByLabelText('Name of the policy and of its role')).toHaveProperty('readOnly', true);
    expect(screen.getByText(/The rules have changed since/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /Apply again…/ }));
    expect(planItems()).toEqual([
      'Change the policy auser-buser-bucket1 to the document shown',
      'Take the role auser-buser-bucket1 from the user buser, keeping their other roles',
    ]);
    api.on({
      'PUT /policies/auser-buser-bucket1': (call) =>
        json(200, { name: 'auser-buser-bucket1', ...(JSON.parse(call.body) as object), built_in: false, created_at: CREATED }),
    });
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/users/buser').length).toBeGreaterThan(1);
    });
    expect(JSON.parse(api.callsTo('PUT', '/users/buser').at(-1)?.body ?? '')).toEqual({
      roles: ['read-only'],
      groups: [],
      disabled: false,
    });
    await waitFor(() => {
      expect(screen.queryByText(/The rules have changed since/)).toBeNull();
    });
  });

  it('says that a policy whose rules are gone still holds, and takes it away when asked', async () => {
    const api = setUp();
    render(<ComposerScreen />);
    await dragAlbiesRule();
    await screen.findByText('The node finds no fault in the policy.');
    fireEvent.click(screen.getByRole('button', { name: /Apply…/ }));
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/Applied as the policy and role auser-bucket1/);

    fireEvent.click(screen.getByRole('button', { name: 'Take auser out of Who of rule 1' }));
    const orphan = screen.getByRole('article', { name: 'Applied earlier: auser-bucket1' });
    expect(orphan.textContent).toContain('still holds for auser');
    api.on({ 'GET /users/auser': () => json(200, user('auser', ['read-only', 'auser-bucket1'])) });
    fireEvent.click(within(orphan).getByRole('button', { name: 'Take it away…' }));
    fireEvent.click(within(orphan).getByRole('button', { name: 'Take it away now' }));
    // Taken from auser; its policy and role are still on the node, and it says so.
    await waitFor(() => {
      expect(screen.getByRole('article', { name: 'Applied earlier: auser-bucket1' }).textContent).toContain(
        'is given to nobody by the composer',
      );
    });
    expect(screen.getByRole('article', { name: 'Applied earlier: auser-bucket1' }).textContent).toContain(
      'Left on the node: the policy auser-bucket1 and the role auser-bucket1',
    );
    expect(JSON.parse(api.callsTo('PUT', '/users/auser').at(-1)?.body ?? '')).toEqual({
      roles: ['read-only'],
      groups: [],
      disabled: false,
    });
  });

  it('says what is left on the node of an apply that stopped, once its rule is gone, and lets another name be chosen', async () => {
    const api = setUp();
    api.on({ 'POST /roles': () => refusal(409, 'EntityAlreadyExists', 'The role exists already') });
    render(<ComposerScreen />);
    await dragAlbiesRule();
    await screen.findByText('The node finds no fault in the policy.');
    fireEvent.click(screen.getByRole('button', { name: /Apply…/ }));
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/refused; nothing after it was done/);

    // The role's name is taken: another may be chosen, and the policy made is said to be left behind.
    const name = screen.getByLabelText('Name of the policy and of its role');
    expect(name).toHaveProperty('readOnly', false);
    fireEvent.change(name, { target: { value: 'auser-bucket1-b' } });
    expect(screen.getByText(/The policy auser-bucket1 made earlier for these rules is left on the node/)).toBeTruthy();

    // Under the new name it stops again after its policy is made; the retry goes on from there.
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await screen.findByText('The node finds no fault in the policy.');
    fireEvent.click(screen.getByRole('button', { name: /Apply…/ }));
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/policies')).toHaveLength(2);
    });
    await screen.findByText(/refused; nothing after it was done/);
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    fireEvent.click(screen.getByRole('button', { name: /Apply again…/ }));
    expect(planItems()[0]).toBe('Change the policy auser-bucket1-b to the document shown');
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    fireEvent.click(screen.getByRole('button', { name: 'Take auser out of Who of rule 1' }));
    const left = screen.getByRole('article', { name: 'Applied earlier: auser-bucket1' });
    expect(left.textContent).toContain('Left on the node: the policy auser-bucket1;');
    expect(within(left).queryByRole('button', { name: 'Take it away…' })).toBeNull();
    expect(api.callsTo('PUT', '/users/auser')).toHaveLength(0);
  });

  it('never offers or takes another set of people\'s policy name', async () => {
    const api = setUp();
    for (const name of ['buser', 'alluser']) {
      api.on({
        [`GET /users/${name}`]: () => json(200, user(name)),
        [`PUT /users/${name}`]: (call) => json(200, { ...user(name), ...(JSON.parse(call.body) as object) }),
      });
    }
    render(<ComposerScreen />);
    for (const person of ['auser (user)', 'buser (user)', 'alluser (user)']) {
      drag(await chip(person), zone('Who of rule 1'));
    }
    drag(await chip('bucket1 (place)'), zone('Where of rule 1'));
    drag(await chip('Read objects (ability)'), zone('May of rule 1'));
    drag(await chip('auser (user)'), zone('A new rule'));
    drag(await chip('buser (user)'), zone('Who of rule 2'));
    drag(await chip('staff (group)'), zone('Who of rule 2'));
    drag(await chip('bucket1 (place)'), zone('Where of rule 2'));
    drag(await chip('Read objects (ability)'), zone('May of rule 2'));

    const names = screen.getAllByLabelText('Name of the policy and of its role');
    expect(names.map((input) => (input as HTMLInputElement).value)).toEqual(['auser-buser-bucket1', 'auser-buser-bucket1-2']);
    // Once the first is applied, the second may not take its name.
    await waitFor(() => {
      expect(screen.getAllByText('The node finds no fault in the policy.')).toHaveLength(2);
    });
    fireEvent.click(screen.getAllByRole('button', { name: /Apply…/ })[0] as HTMLElement);
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/Applied as the policy and role auser-buser-bucket1\./);
    fireEvent.change(screen.getAllByLabelText('Name of the policy and of its role')[1] as HTMLElement, {
      target: { value: 'auser-buser-bucket1' },
    });
    expect(screen.getByText(/auser-buser-bucket1 is the policy of other rules on this screen/)).toBeTruthy();
    // The second card's button: the first's says "Apply again…".
    expect(screen.getAllByRole('button', { name: /^Apply…$/ }).at(-1)).toHaveProperty('disabled', true);
    expect(screen.getAllByRole('button', { name: /^Apply…$/ })).toHaveLength(1);
  });

  it('gives a group the role, keeping its roles, and checks no group with the node', async () => {
    const api = setUp();
    api.on({
      'GET /groups/staff': () => json(200, { name: 'staff', roles: ['read-only'], created_at: CREATED }),
      'PUT /groups/staff': (call) => json(200, { name: 'staff', ...(JSON.parse(call.body) as object), created_at: CREATED }),
    });
    render(<ComposerScreen />);
    drag(await chip('staff (group)'), zone('Who of rule 1'));
    drag(await chip('bucket2 (place)'), zone('Where of rule 1'));
    drag(await chip('Read objects (ability)'), zone('May of rule 1'));
    await screen.findByText('The node finds no fault in the policy.');
    fireEvent.click(screen.getByRole('button', { name: /Apply…/ }));
    expect(planItems().at(-1)).toBe('Give the group staff the role staff-bucket2, keeping the roles it has');
    fireEvent.click(screen.getByRole('button', { name: /Apply now/ }));
    await screen.findByText(/Applied as the policy and role staff-bucket2/);
    expect(JSON.parse(api.callsTo('PUT', '/groups/staff')[0]?.body ?? '')).toEqual({ roles: ['read-only', 'staff-bucket2'] });
    expect(screen.getByRole('button', { name: /Check it/ })).toHaveProperty('disabled', true);
    expect(screen.getByText(/a group is checked by asking about one of its users/)).toBeTruthy();
  });

  it('adds a prefix as a place, and keeps an ability granted on the whole bucket out of a prefix', async () => {
    setUp();
    render(<ComposerScreen />);
    await chip('bucket1 (place)');
    fireEvent.change(screen.getByLabelText('Bucket of the prefix'), { target: { value: 'bucket2' } });
    fireEvent.change(screen.getByLabelText('Prefix'), { target: { value: 'photos/' } });
    fireEvent.submit(screen.getByRole('form', { name: 'Add a prefix of a bucket as a place' }));
    drag(await chip('bucket2 under photos/ (place)'), zone('Where of rule 1'));
    drag(await chip('auser (user)'), zone('Who of rule 1'));
    drag(await chip('Read objects (ability)'), zone('May of rule 1'));
    expect(shownDocument()).toEqual({
      Version: '2012-10-17',
      Statement: [{ Sid: 'Rule1Allow1', Effect: 'Allow', Action: ['s3:GetObject'], Resource: ['arn:aws:s3:::bucket2/photos/*'] }],
    });
    drag(await chip('Create sub-buckets (ability)'), zone('May of rule 1'));
    expect(screen.getByText(/Create sub-buckets is granted on a whole bucket, not on a prefix/)).toBeTruthy();
    expect(screen.getByRole('button', { name: /Apply…/ })).toHaveProperty('disabled', true);
  });

  it('makes no rule of a sentence it cannot read for certain, and says why', async () => {
    setUp();
    render(<ComposerScreen />);
    await chip('auser (user)');
    fireEvent.change(screen.getByLabelText('In your own words: who, what and where'), {
      target: { value: 'auser can read in bucket1 but not in bucket2' },
    });
    fireEvent.click(screen.getByRole('button', { name: /Make a rule/ }));
    await screen.findByText(/No rule was made: "bucket2" is named after a word that takes away/);
    expect(within(zone('Who of rule 1')).queryByText(/auser/)).toBeNull();
  });

  it('tells a node of an older release, without the catalogue, why, and offers nothing', async () => {
    const api = setUp();
    api.on({ 'GET /policy-catalogue': () => refusal(404, 'NotFound', 'Not found') });
    render(<ComposerScreen />);
    await screen.findByRole('alert');
    expect(screen.queryByRole('group', { name: 'Who of rule 1' })).toBeNull();
  });

  it('tells a caller without the catalogue why, and offers nothing', async () => {
    const api = setUp();
    api.on({ 'GET /policy-catalogue': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<ComposerScreen />);
    await screen.findByRole('alert');
    expect(screen.getByRole('alert').textContent).toContain('JSON on the Policies screen');
    expect(screen.queryByRole('group', { name: 'Who of rule 1' })).toBeNull();
  });
});
