import { describe, expect, it } from 'vitest';

import {
  ABILITIES,
  advise,
  audiencesOf,
  complete,
  composeDocument,
  describeRule,
  emptyRule,
  offeredAbilities,
  parseChip,
  probesOf,
  putChip,
  resourcesAt,
  suggestName,
  takeChip,
  validName,
  type ComposeCatalogue,
  type Rule,
} from './compose';
import { readIntent } from './intent';
import { readPolicy } from './read';
import { writePolicy } from './write';

// The composer of Goal Q: rules to documents, words and advice, and the
// sentence helper. Albie's example is the first case of each.

const BUCKET = 'arn:aws:s3:::{bucket}';
const OBJECT = 'arn:aws:s3:::{bucket}/{key}';

/** Every action the abilities name, with the template the node's catalogue gives it. */
const CATALOGUE: ComposeCatalogue = {
  version: '2012-10-17',
  actions: [
    ...['s3:ListBucket', 's3:GetBucketLocation', 's3:ListBucketVersions', 's3:ListSubBuckets', 's3:GetSubBucketPolicy']
      .concat(['s3:PutSubBucket', 's3:DeleteSubBucket', 's3:GetBucketPolicy', 's3:PutBucketPolicy', 's3:DeleteBucketPolicy'])
      .map((name) => ({ name, resources: [BUCKET] })),
    ...['s3:GetObject', 's3:PutObject', 's3:AbortMultipartUpload', 's3:ListMultipartUploadParts', 's3:DeleteObject']
      .concat(['s3:DeleteObjectVersion', 's3:GetObjectTagging', 's3:PutObjectTagging', 's3:DeleteObjectTagging', 's3:GetObjectVersion'])
      .map((name) => ({ name, resources: [OBJECT] })),
    { name: 's3:ListAllMyBuckets', resources: ['arn:aws:s3:::*'] },
    { name: 'admin:GetUser', resources: ['arn:cactusfs:admin:::user/{name}'] },
  ],
};

const OFFERED = offeredAbilities(CATALOGUE);

const KNOWN = {
  users: ['buser', 'auser', 'alluser'],
  groups: ['staff'],
  buckets: ['bucket1', 'bucket2', 'bucket3'],
};

/** Albie's rule: auser may read, write and create sub-buckets in bucket1, and never delete objects there. */
const ALBIES_RULE: Rule = {
  id: 1,
  who: [{ kind: 'user', name: 'auser' }],
  may: ['read', 'write', 'create-sub-buckets'],
  never: ['delete'],
  where: [{ bucket: 'bucket1', prefix: '' }],
};

describe('the policy a rule comes to', () => {
  it("is Albie's example as an Allow of objects, an Allow of sub-buckets and a Deny of deleting", () => {
    const policy = composeDocument([ALBIES_RULE], CATALOGUE);
    expect(JSON.parse(writePolicy(policy).text)).toEqual({
      Version: '2012-10-17',
      Statement: [
        {
          Sid: 'Rule1Allow1',
          Effect: 'Allow',
          Action: ['s3:GetObject', 's3:PutObject', 's3:AbortMultipartUpload', 's3:ListMultipartUploadParts'],
          Resource: ['arn:aws:s3:::bucket1/*'],
        },
        { Sid: 'Rule1Allow2', Effect: 'Allow', Action: ['s3:PutSubBucket'], Resource: ['arn:aws:s3:::bucket1'] },
        {
          Sid: 'Rule1Deny1',
          Effect: 'Deny',
          Action: ['s3:DeleteObject', 's3:DeleteObjectVersion'],
          Resource: ['arn:aws:s3:::bucket1/*'],
        },
      ],
    });
  });

  it('names its statements by the number the rule has on the screen', () => {
    const policy = composeDocument([ALBIES_RULE, { ...ALBIES_RULE, id: 7 }], CATALOGUE, (rule) => (rule.id === 7 ? 3 : 1));
    expect((policy.statements ?? []).map((statement) => statement.sid)).toEqual([
      'Rule1Allow1',
      'Rule1Allow2',
      'Rule1Deny1',
      'Rule3Allow1',
      'Rule3Allow2',
      'Rule3Deny1',
    ]);
  });

  it('is read back by the reader as it was written', () => {
    const rules: Rule[] = [
      ALBIES_RULE,
      { ...ALBIES_RULE, id: 2, may: ['list', 'tag', 'versions'], never: [], where: [{ bucket: 'bucket2', prefix: 'photos/' }] },
    ];
    const policy = composeDocument(rules, CATALOGUE);
    const reading = readPolicy(writePolicy(policy).text, 'identity', {
      version: CATALOGUE.version,
      actions: CATALOGUE.actions,
      condition_keys: [],
    });
    expect(reading).toEqual({ status: 'read', policy, marks: [] });
  });

  it('names every key under a prefix, and the bucket for an action on the bucket', () => {
    const place = { bucket: 'bucket2', prefix: 'photos/' };
    expect(resourcesAt([OBJECT], place)).toEqual(['arn:aws:s3:::bucket2/photos/*']);
    expect(resourcesAt([BUCKET], place)).toEqual(['arn:aws:s3:::bucket2']);
    expect(resourcesAt(['arn:aws:s3:::*'], place)).toEqual([]);
    expect(resourcesAt(['arn:cactusfs:admin:::user/{name}'], place)).toEqual([]);
  });

  it('names the keys of a nested sub-bucket by its whole path (ADR-0039)', () => {
    const place = { bucket: 'bucket2', prefix: 'a/b/' };
    expect(resourcesAt([OBJECT], place)).toEqual(['arn:aws:s3:::bucket2/a/b/*']);
    expect(resourcesAt([BUCKET], place)).toEqual(['arn:aws:s3:::bucket2']);
    const rule: Rule = { ...emptyRule(1), who: [{ kind: 'user', name: 'auser' }], may: ['read'], where: [place] };
    const policy = composeDocument([rule], CATALOGUE);
    expect(writePolicy(policy).text).toContain('"arn:aws:s3:::bucket2/a/b/*"');
    expect(describeRule(rule)).toContain('in bucket2 under a/b/');
  });

  it('gives each place its resources in one statement', () => {
    const rule: Rule = {
      ...emptyRule(1),
      who: [{ kind: 'user', name: 'auser' }],
      may: ['read'],
      where: [
        { bucket: 'bucket1', prefix: '' },
        { bucket: 'bucket3', prefix: '' },
      ],
    };
    const [statement] = composeDocument([rule], CATALOGUE).statements ?? [];
    expect(statement?.resource).toEqual({ form: 'list', values: ['arn:aws:s3:::bucket1/*', 'arn:aws:s3:::bucket3/*'] });
  });

  it('leaves out of the Allow what the rule also says Never of', () => {
    const rule: Rule = { ...ALBIES_RULE, may: ['read', 'delete'], never: ['delete'] };
    const statements = composeDocument([rule], CATALOGUE).statements ?? [];
    expect(statements.map((statement) => [statement.effect, statement.action])).toEqual([
      ['Allow', { form: 'list', values: ['s3:GetObject'] }],
      ['Deny', { form: 'list', values: ['s3:DeleteObject', 's3:DeleteObjectVersion'] }],
    ]);
  });
});

describe('the abilities', () => {
  it('are offered only when the catalogue lists every action of them', () => {
    expect(OFFERED.map((ability) => ability.id)).toEqual(ABILITIES.map((ability) => ability.id));
    const older = { ...CATALOGUE, actions: CATALOGUE.actions.filter((action) => !action.name.includes('SubBucket')) };
    expect(offeredAbilities(older).map((ability) => ability.id)).not.toContain('create-sub-buckets');
    expect(offeredAbilities(older).map((ability) => ability.id)).toContain('read');
  });
});

describe('a rule', () => {
  it('takes a chip only in a zone it fits, once, and an ability in one of May and Never', () => {
    let rule = emptyRule(1);
    rule = putChip(rule, { kind: 'person', person: { kind: 'user', name: 'auser' } }, 'who');
    rule = putChip(rule, { kind: 'person', person: { kind: 'user', name: 'auser' } }, 'who');
    rule = putChip(rule, { kind: 'person', person: { kind: 'user', name: 'buser' } }, 'where');
    rule = putChip(rule, { kind: 'ability', ability: 'delete' }, 'may');
    rule = putChip(rule, { kind: 'ability', ability: 'delete' }, 'never');
    rule = putChip(rule, { kind: 'place', place: { bucket: 'bucket1', prefix: '' } }, 'where');
    expect(rule).toEqual({
      id: 1,
      who: [{ kind: 'user', name: 'auser' }],
      may: [],
      never: ['delete'],
      where: [{ bucket: 'bucket1', prefix: '' }],
    });
    expect(takeChip(rule, 'never', 0).never).toEqual([]);
  });

  it('is said in plain words', () => {
    expect(describeRule(ALBIES_RULE)).toBe(
      'auser may read objects, write objects and create sub-buckets in bucket1, and may never delete objects there. Nothing else is granted by this rule.',
    );
    expect(describeRule({ ...ALBIES_RULE, may: [], where: [{ bucket: 'bucket2', prefix: 'photos/' }] })).toBe(
      'auser may never delete objects in bucket2 under photos/. This rule grants nothing; it only takes away.',
    );
    expect(describeRule(emptyRule(3))).toBe('Nobody yet: nothing is allowed or taken away yet.');
  });
});

describe('a dragged chip', () => {
  it('is taken only in the shapes the composer makes', () => {
    const chips = [
      { kind: 'person', person: { kind: 'user', name: 'auser' } },
      { kind: 'person', person: { kind: 'group', name: 'staff' } },
      { kind: 'place', place: { bucket: 'bucket1', prefix: 'photos/' } },
      { kind: 'ability', ability: 'create-sub-buckets' },
    ];
    for (const chip of chips) {
      expect(parseChip(JSON.stringify(chip))).toEqual(chip);
    }
    // Only what a chip is made of is kept.
    expect(parseChip('{"kind":"ability","ability":"read","extra":1}')).toEqual({ kind: 'ability', ability: 'read' });
    for (const text of [
      '',
      'auser',
      'null',
      '[]',
      '{"kind":"person","person":{"kind":"root","name":"x"}}',
      '{"kind":"person","person":{"kind":"user","name":""}}',
      '{"kind":"place","place":{"bucket":"bucket1"}}',
      '{"kind":"ability","ability":"everything"}',
    ]) {
      expect(parseChip(text)).toBeUndefined();
    }
  });
});

describe('the advice', () => {
  const texts = (rule: Rule) => advise(rule, OFFERED).map((advice) => `${advice.level}: ${advice.text}`);

  it('names what a rule lacks', () => {
    expect(advise(emptyRule(1), OFFERED).map((advice) => advice.level)).toEqual(['missing', 'missing', 'missing']);
    expect(complete(emptyRule(1), OFFERED)).toBe(false);
  });

  it("for Albie's rule: listing, with a fix; that writing replaces; what a sub-bucket's policy can do", () => {
    const advice = advise(ALBIES_RULE, OFFERED);
    expect(advice.map((item) => item.level)).toEqual(['tip', 'warning', 'warning']);
    expect(advice[0]?.text).toContain('list');
    expect(advice[0]?.fix?.label).toBe('Add List contents');
    expect(advice[0]?.fix?.rule.may).toEqual(['read', 'write', 'create-sub-buckets', 'list']);
    expect(advice[1]?.text).toContain('replaces it');
    expect(advice[2]?.text).toContain("sets its policy");
    expect(complete(ALBIES_RULE, OFFERED)).toBe(true);
  });

  it('offers List contents to a rule that only creates sub-buckets (PLAN Goal U)', () => {
    const rule: Rule = { ...ALBIES_RULE, may: ['create-sub-buckets'], never: [] };
    const fix = advise(rule, OFFERED).find((item) => item.fix?.label === 'Add List contents');
    expect(fix?.text).toContain('find the bucket in their list of buckets');
    expect(fix?.fix?.rule.may).toEqual(['create-sub-buckets', 'list']);
    // Said once: a rule that also reads objects is told so by the tip of reading.
    expect(advise(ALBIES_RULE, OFFERED).filter((item) => item.fix?.label === 'Add List contents')).toHaveLength(1);
  });

  it('offers Never delete to a rule that writes and says nothing of deleting', () => {
    const rule: Rule = { ...ALBIES_RULE, may: ['list', 'write'], never: [] };
    const fix = advise(rule, OFFERED).find((item) => item.fix?.label === 'Never delete')?.fix;
    expect(fix?.rule.never).toEqual(['delete']);
  });

  it('warns of a prefix that lists the whole bucket, a wildcard in a prefix, a policy that lets anyone in', () => {
    const rule: Rule = {
      ...ALBIES_RULE,
      may: ['list', 'bucket-policy'],
      never: [],
      where: [{ bucket: 'bucket1', prefix: 'a*/' }],
    };
    expect(texts(rule)).toEqual([
      'missing: The prefix a*/ has a * or a ?, which a policy reads as a wildcard. Name the prefix as it is written.',
      'missing: Manage bucket policy is granted on a whole bucket, not on a prefix: at bucket1 under a*/ it would reach all of bucket1. Put the bucket itself in Where, or take Manage bucket policy out.',
      'warning: Listing is granted on the whole bucket: the names of objects outside the prefix can be listed too.',
      "warning: Whoever manages a bucket's policy can let anyone in, themselves included.",
    ]);
  });

  it('refuses at a prefix every ability that is granted on the whole bucket, and says so of a Never', () => {
    const rule: Rule = {
      ...ALBIES_RULE,
      may: ['read', 'create-sub-buckets', 'see-sub-buckets', 'versions'],
      never: ['delete', 'delete-sub-buckets'],
      where: [{ bucket: 'bucket1', prefix: 'photos/' }],
    };
    const advice = advise(rule, OFFERED);
    expect(advice.filter((item) => item.level === 'missing').map((item) => item.text.split(' is granted')[0])).toEqual([
      'Create sub-buckets',
      'See sub-buckets',
      'Read old versions',
    ]);
    expect(advice.map((item) => item.text)).toContain('Never delete sub-buckets covers the whole bucket, not only the prefix.');
    expect(advice.map((item) => item.text)).not.toContain('Never delete objects covers the whole bucket, not only the prefix.');
    expect(complete({ ...rule, may: ['read'] }, OFFERED)).toBe(true);
    expect(OFFERED.find((ability) => ability.id === 'read')?.bucketWide).toBe(false);
    expect(OFFERED.find((ability) => ability.id === 'versions')?.bucketWide).toBe(true);
  });

  it('refuses a bucket name with a wildcard', () => {
    const rule: Rule = { ...ALBIES_RULE, where: [{ bucket: '*', prefix: '' }] };
    expect(advise(rule, OFFERED)[0]).toEqual({ level: 'missing', text: 'The bucket * has a * , ? or /: name a bucket that is there.' });
  });

  it('says that a rule of Never alone lets nobody do anything', () => {
    expect(texts({ ...ALBIES_RULE, may: [] })).toEqual([
      'tip: With nothing in May this rule only takes away: it lets nobody do anything.',
    ]);
  });
});

describe('audiences, names and probes', () => {
  it('puts the rules of the same people in one policy, whatever their order', () => {
    const rules: Rule[] = [
      { ...ALBIES_RULE, who: [{ kind: 'user', name: 'auser' }, { kind: 'group', name: 'staff' }] },
      { ...ALBIES_RULE, id: 2, who: [{ kind: 'group', name: 'staff' }, { kind: 'user', name: 'auser' }] },
      { ...ALBIES_RULE, id: 3, who: [{ kind: 'user', name: 'buser' }] },
      { ...emptyRule(4) },
    ];
    const audiences = audiencesOf(rules);
    expect(audiences.map((audience) => audience.rules.map((rule) => rule.id))).toEqual([[1, 2], [3]]);
    expect(suggestName(audiences[0] as (typeof audiences)[number])).toBe('auser-staff-bucket1');
  });

  it('suggests a name a policy may have', () => {
    const name = suggestName({ key: '', who: [{ kind: 'user', name: 'x'.repeat(70) }], rules: [] });
    expect(validName(name)).toBe(true);
    expect(validName('auser-bucket1')).toBe(true);
    expect(validName('-auser')).toBe(false);
    expect(validName('a b')).toBe(false);
  });

  it("asks of Albie's rule every action of May as allowed and of Never as refused, of a key at the place", () => {
    const probes = probesOf([ALBIES_RULE], CATALOGUE);
    expect(probes.map((probe) => `${probe.action} ${probe.key ?? '-'} ${probe.expected}`)).toEqual([
      's3:GetObject example-object allowed',
      's3:PutObject example-object allowed',
      's3:AbortMultipartUpload example-object allowed',
      's3:ListMultipartUploadParts example-object allowed',
      's3:PutSubBucket - allowed',
      's3:DeleteObject example-object refused',
      's3:DeleteObjectVersion example-object refused',
    ]);
    expect(probesOf([{ ...ALBIES_RULE, who: [{ kind: 'group', name: 'staff' }] }], CATALOGUE)).toEqual([]);
  });
});

describe('the sentence helper', () => {
  it("reads Albie's request", () => {
    expect(
      readIntent(
        'auser can only read, write, create subbucket and not delete objects in bucket1',
        KNOWN,
        OFFERED,
      ),
    ).toEqual({
      who: [{ kind: 'user', name: 'auser' }],
      may: ['read', 'write', 'create-sub-buckets'],
      never: ['delete'],
      where: [{ bucket: 'bucket1', prefix: '' }],
      unknown: [],
      notOffered: [],
    });
  });

  it.each([
    ['buser may download and upload in bucket2', ['buser'], ['read', 'write'], [], ['bucket2']],
    ["alluser can't delete objects or remove sub-buckets in bucket3", ['alluser'], [], ['delete', 'delete-sub-buckets'], ['bucket3']],
    ['auser cannot delete but can list and read in bucket1.', ['auser'], ['list', 'read'], ['delete'], ['bucket1']],
    ['let the group staff see sub-buckets and make folders in BUCKET2', ['staff'], ['see-sub-buckets', 'create-sub-buckets'], [], ['bucket2']],
    ['auser and buser: read, never write; tag in bucket1 and bucket3', ['auser', 'buser'], ['read', 'tag'], ['write'], ['bucket1', 'bucket3']],
    ['auser can read old versions in bucket1/photos', ['auser'], ['versions'], [], ['bucket1 photos/']],
    // A nested sub-bucket, as a path or as the resource it is (ADR-0039).
    ['auser can read in bucket1/a/b', ['auser'], ['read'], [], ['bucket1 a/b/']],
    ['auser can read and write in bucket1/a/b/*', ['auser'], ['read', 'write'], [], ['bucket1 a/b/']],
    ['in bucket1 and bucket2 auser may read and tag', ['auser'], ['read', 'tag'], [], ['bucket1', 'bucket2']],
    ['auser may remove the tags of objects in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may put tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete objects and their tags in bucket1', ['auser'], ['delete', 'tag'], [], ['bucket1']],
    ['auser may delete a tag in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may remove the tag in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may remove any tag in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete tag in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may write a tag in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser can tag objects in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete object tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete object tag in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete file tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete objects tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete the objects tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete all object tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete content tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may delete data tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may remove object tagging in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may write object tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
    ['auser may upload file tags in bucket1', ['auser'], ['tag'], [], ['bucket1']],
  ])('reads %j', (sentence, who, may, never, where) => {
    const intent = readIntent(sentence, KNOWN, OFFERED);
    expect(intent.who.map((person) => person.name)).toEqual(who);
    expect(intent.may).toEqual(may);
    expect(intent.never).toEqual(never);
    expect(intent.where.map((place) => (place.prefix === '' ? place.bucket : `${place.bucket} ${place.prefix}`))).toEqual(where);
    expect(intent.unknown).toEqual([]);
  });

  // Each of these once gave an Allow of what the sentence took away (the review of Goal Q).
  it.each([
    ['auser should never be able to delete in bucket1', ['delete']],
    ['auser is not allowed to delete in bucket1', ['delete']],
    ['auser is not able to delete in bucket1', ['delete']],
    ["auser isn't allowed to delete in bucket1", ['delete']],
    ['auser is forbidden to delete in bucket1', ['delete']],
    ['auser is denied delete in bucket1', ['delete']],
    ['deny auser delete in bucket1', null],
    ['Never let auser delete in bucket1', null],
    ["Don't let auser delete in bucket1", null],
    ['auser can read in bucket1 but not in bucket2', null],
    ['auser can read; buser can delete in bucket1', null],
    ['everyone except auser can read bucket1', null],
    ['auser can never, ever in bucket1', null],
    ['auser must not remove or overwrite objects in bucket1', ['delete', 'write']],
    // The second review of Goal Q.
    ['auser may do all but delete in bucket1', null],
    ['auser may do everything but delete in bucket1', null],
    ['auser may do anything but delete in bucket1', null],
    ['auser may read in bucket1 and buser may delete', null],
    ['auser and buser may read, and auser may delete', null],
    ['auser can read in bucket1 and delete in bucket2', null],
    ['auser can delete objects other than old versions in bucket1', null],
    ['auser can read and write, besides delete, in bucket1', ['delete']],
    ['auser can read and write but delete nothing in bucket1', null],
    ['auser can read and write but delete is off limits in bucket1', null],
    // The third review of Goal Q.
    ['auser may delete versions only in bucket1', null],
    ['auser may read and write in bucket1, and in bucket2 read', null],
    ['auser may write in bucket1 and bucket2 read', null],
    ['auser may read and write in bucket1, but in bucket2 only read', null],
    ['auser may copy from bucket1', null],
    ['auser may copy files out of bucket1', null],
    // The fourth review of Goal Q.
    ['auser may view and remove folders in bucket1', null],
    ['auser may list and delete folders in bucket1', null],
    ['auser may save and delete subbuckets in bucket1', null],
    ['auser may delete or read versions in bucket1', null],
    ['auser may delete objects in folders in bucket1', null],
    ['auser may delete files inside sub-buckets in bucket1', null],
    ['auser may read in folders but not delete in bucket1', null],
    ["alluser can't delete or remove sub-buckets in bucket3", null],
    // The fifth review of Goal Q.
    ['auser can view, remove, create folders in bucket1', null],
    ['auser can read, delete, create sub-buckets in bucket1', null],
    ['auser may delete, create folders in bucket1', null],
    ['auser may remove, add sub-buckets in bucket1', null],
    ['auser may view as well as remove folders in bucket1', null],
    ['auser may versions delete in bucket1', null],
    ['auser may tags delete in bucket1', null],
    ['auser may folders delete in bucket1', null],
    // The sixth review of Goal Q.
    ['auser may delete object versions in bucket1', null],
    ['auser may delete file versions in bucket1', null],
    ['auser may delete the file history in bucket1', null],
    ['auser may read, write and create sub-buckets in bucket1', null],
  ])('never allows what %j takes away', (sentence, never) => {
    const intent = readIntent(sentence, KNOWN, OFFERED);
    if (never === null) {
      // No rule is made of it at all.
      expect(intent.refused).toBeDefined();
    } else {
      expect(intent.refused).toBeUndefined();
      expect(intent.never).toEqual(never);
      expect(intent.may).not.toContain('delete');
    }
  });

  it('makes no rule of a name that is also one of its words', () => {
    const intent = readIntent('auser can write but not delete in bucket1', { ...KNOWN, users: [...KNOWN.users, 'not'] }, OFFERED);
    expect(intent.refused).toContain('"not" is a name here');
  });

  it('reads "create" alone as nothing, and "create but not delete sub-buckets" as a Never of deleting them', () => {
    expect(readIntent('auser can create in bucket1', KNOWN, OFFERED).may).toEqual([]);
    const intent = readIntent('auser can create but not delete sub-buckets in bucket1', KNOWN, OFFERED);
    expect(intent.may).toEqual([]);
    expect(intent.never).toEqual(['delete-sub-buckets']);
    expect(intent.unknown).toEqual(['create']);
    expect(intent.refused).toContain('"create sub-buckets"');
  });

  it('never puts in May an ability named after a negation in the same part of a sentence (property)', () => {
    // A seeded generator (no dependency): a negation, then words that do not end the part, then a verb.
    let seed = 20261209;
    const next = (n: number) => {
      seed = (seed * 1103515245 + 12345) % 2147483648;
      return seed % n;
    };
    const negations = ['not', 'never', 'cannot', "can't", 'is not allowed to', 'must not', 'forbidden to', 'denied', 'no longer', "isn't able to"];
    const between = ['', 'be able to', 'allowed to', 'let them', 'ever', 'please', 'can', 'may', 'be allowed to', 'and'];
    const verbs: [string, string][] = [
      ['delete', 'delete'],
      ['remove', 'delete'],
      ['write', 'write'],
      ['upload', 'write'],
      ['read', 'read'],
      ['tag', 'tag'],
      ['list', 'list'],
      ['remove sub-buckets', 'delete-sub-buckets'],
      ['create folders', 'create-sub-buckets'],
    ];
    for (let i = 0; i < 2000; i += 1) {
      const [verb, ability] = verbs[next(verbs.length)] ?? ['delete', 'delete'];
      const sentence = [
        'auser',
        ['can read and', 'may', ''][next(3)],
        negations[next(negations.length)],
        between[next(between.length)],
        between[next(between.length)],
        verb,
        'objects in bucket1',
      ].join(' ');
      const intent = readIntent(sentence, KNOWN, OFFERED);
      expect(intent.may, sentence).not.toContain(ability);
    }
  });

  it('never reads a verb before tags or versions as deleting or writing objects (property)', () => {
    let seed = 7;
    const next = (n: number) => {
      seed = (seed * 1103515245 + 12345) % 2147483648;
      return seed % n;
    };
    const verbs = [
      'delete', 'remove', 'erase', 'write', 'put', 'upload', 'overwrite', 'store', 'destroy', 'read and delete',
      'view or remove', 'write and erase', 'read, delete, create', 'remove, add', 'view as well as remove', 'delete, make',
    ];
    const nouns = ['tags', 'tag', 'tagging', 'versions', 'version', 'history', 'folders', 'sub-buckets'];
    const between = ['', 'the', 'old', 'the old', 'all', 'any', 'object', 'the file', 'objects', 'all data', 'content'];
    for (let i = 0; i < 500; i += 1) {
      const sentence = `auser may ${verbs[next(verbs.length)] ?? ''} ${between[next(between.length)] ?? ''} ${nouns[next(nouns.length)] ?? ''} of objects in bucket1`;
      const intent = readIntent(sentence, KNOWN, OFFERED);
      if (intent.refused === undefined) {
        expect(intent.may, sentence).not.toContain('delete');
        expect(intent.may, sentence).not.toContain('write');
      }
    }
  });

  it('says what it does not know: a name after "in" or "user", an ability the node does not offer', () => {
    const intent = readIntent(
      'user called zuser can read in bucket9',
      KNOWN,
      OFFERED.filter((ability) => ability.id !== 'read'),
    );
    expect(intent.unknown).toEqual(['zuser', 'bucket9']);
    expect(intent.notOffered).toEqual(['Read objects']);
    expect(intent.may).toEqual([]);
    expect(intent.refused).toContain('These words were not understood: zuser, bucket9');
  });
});
