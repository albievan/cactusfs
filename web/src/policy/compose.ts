import type { PolicyModel, Statement } from './model';

// The policy composer (PLAN Goal Q): rules made of people, abilities and
// places, and the identity policy each comes to. The composer writes
// documents and decides nothing (ADR-0032): what a document allows is the
// node's to say - it validates each as it is composed and explains each
// decision once it is applied. An ability is a name in plain words for a
// list of the catalogue's actions; it is offered only when the answering
// node's catalogue lists every one of them.

/** What the composer needs of the node's catalogue: the actions and the templates of their resources. */
export interface ComposeCatalogue {
  version: string;
  actions: readonly { name: string; resources: readonly string[] }[];
}

/** The abilities, by a name of their own. */
export type AbilityId =
  | 'list'
  | 'read'
  | 'write'
  | 'delete'
  | 'tag'
  | 'versions'
  | 'see-sub-buckets'
  | 'create-sub-buckets'
  | 'delete-sub-buckets'
  | 'bucket-policy';

/** Something a person may be let do, in plain words, and the actions it is. */
export interface Ability {
  id: AbilityId;
  /** As a chip shows it: "Read objects". */
  label: string;
  /** As a sentence says it: "read objects". */
  phrase: string;
  /** A Bootstrap icon. */
  icon: string;
  /** The actions of the catalogue it is, in the order they are written. */
  actions: readonly string[];
  /**
   * Whether an action of it is asked on a bucket, not on its objects (a
   * template of the catalogue without `{key}`): at a prefix it is granted
   * on the whole bucket. Known once the node's catalogue is read
   * (`offeredAbilities`).
   */
  bucketWide?: boolean;
}

/** Every ability the composer knows, in the order the tray shows them. */
export const ABILITIES: readonly Ability[] = [
  {
    id: 'list',
    label: 'List contents',
    phrase: 'list what is in it',
    icon: 'bi-list-ul',
    actions: ['s3:ListBucket', 's3:GetBucketLocation'],
  },
  { id: 'read', label: 'Read objects', phrase: 'read objects', icon: 'bi-eye', actions: ['s3:GetObject'] },
  {
    id: 'write',
    label: 'Write objects',
    phrase: 'write objects',
    icon: 'bi-pencil',
    actions: ['s3:PutObject', 's3:AbortMultipartUpload', 's3:ListMultipartUploadParts'],
  },
  {
    id: 'delete',
    label: 'Delete objects',
    phrase: 'delete objects',
    icon: 'bi-trash',
    actions: ['s3:DeleteObject', 's3:DeleteObjectVersion'],
  },
  {
    id: 'tag',
    label: 'Tag objects',
    phrase: 'tag objects',
    icon: 'bi-tags',
    actions: ['s3:GetObjectTagging', 's3:PutObjectTagging', 's3:DeleteObjectTagging'],
  },
  {
    id: 'versions',
    label: 'Read old versions',
    phrase: 'read old versions',
    icon: 'bi-clock-history',
    actions: ['s3:ListBucketVersions', 's3:GetObjectVersion'],
  },
  {
    id: 'see-sub-buckets',
    label: 'See sub-buckets',
    phrase: 'see its sub-buckets',
    icon: 'bi-folder2',
    actions: ['s3:ListSubBuckets', 's3:GetSubBucketPolicy'],
  },
  {
    id: 'create-sub-buckets',
    label: 'Create sub-buckets',
    phrase: 'create sub-buckets',
    icon: 'bi-folder-plus',
    actions: ['s3:PutSubBucket'],
  },
  {
    id: 'delete-sub-buckets',
    label: 'Delete sub-buckets',
    phrase: 'delete sub-buckets',
    icon: 'bi-folder-minus',
    actions: ['s3:DeleteSubBucket'],
  },
  {
    id: 'bucket-policy',
    label: 'Manage bucket policy',
    phrase: "manage the bucket's policy",
    icon: 'bi-shield-lock',
    actions: ['s3:GetBucketPolicy', 's3:PutBucketPolicy', 's3:DeleteBucketPolicy'],
  },
];

/** The ability of an ID. */
export function abilityOf(id: AbilityId): Ability {
  const found = ABILITIES.find((ability) => ability.id === id);
  if (found === undefined) {
    throw new Error(`compose: no ability ${id}`);
  }
  return found;
}

/** The abilities the node's catalogue lists every action of, in the tray's order. */
export function offeredAbilities(catalogue: ComposeCatalogue): Ability[] {
  const templates = new Map(catalogue.actions.map((action) => [action.name, action.resources]));
  return ABILITIES.filter((ability) => ability.actions.every((action) => templates.has(action))).map((ability) => ({
    ...ability,
    bucketWide: ability.actions.some((action) =>
      (templates.get(action) ?? []).some((template) => template.includes('{bucket}') && !template.includes('{key}')),
    ),
  }));
}

/** A user or a group, who is given a rule through a role. */
export interface Person {
  kind: 'user' | 'group';
  name: string;
}

/** A bucket, or the objects of a bucket under a prefix ("" for all of them). */
export interface Place {
  bucket: string;
  prefix: string;
}

/** One rule: who may do what where, and what they may never do there. */
export interface Rule {
  /** Unique among the rules of a screen, never reused. */
  id: number;
  who: Person[];
  may: AbilityId[];
  never: AbilityId[];
  where: Place[];
}

/** What the composer's chips carry, from a tray to a rule. */
export type Chip =
  | { kind: 'person'; person: Person }
  | { kind: 'place'; place: Place }
  | { kind: 'ability'; ability: AbilityId };

/**
 * A chip from the text a drag carries, when it is one: anything else -
 * dragged in from another page, or made up - is none.
 */
export function parseChip(text: string): Chip | undefined {
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch {
    return undefined;
  }
  if (typeof value !== 'object' || value === null) {
    return undefined;
  }
  const item = value as Record<string, unknown>;
  const text_ = (field: unknown): field is string => typeof field === 'string';
  if (item.kind === 'person' && typeof item.person === 'object' && item.person !== null) {
    const person = item.person as Record<string, unknown>;
    if ((person.kind === 'user' || person.kind === 'group') && text_(person.name) && person.name !== '') {
      return { kind: 'person', person: { kind: person.kind, name: person.name } };
    }
  }
  if (item.kind === 'place' && typeof item.place === 'object' && item.place !== null) {
    const place = item.place as Record<string, unknown>;
    if (text_(place.bucket) && place.bucket !== '' && text_(place.prefix)) {
      return { kind: 'place', place: { bucket: place.bucket, prefix: place.prefix } };
    }
  }
  if (item.kind === 'ability' && ABILITIES.some((ability) => ability.id === item.ability)) {
    return { kind: 'ability', ability: item.ability as AbilityId };
  }
  return undefined;
}

/** The parts of a rule a chip may be put in. */
export type Zone = 'who' | 'may' | 'never' | 'where';

/** Whether a chip may be put in a zone. */
export function fits(chip: Chip, zone: Zone): boolean {
  switch (chip.kind) {
    case 'person':
      return zone === 'who';
    case 'place':
      return zone === 'where';
    case 'ability':
      return zone === 'may' || zone === 'never';
  }
}

/** The zone a chip goes to when it is dropped on a rule as a whole, or to start a new rule. */
export function zoneOf(chip: Chip): Zone {
  switch (chip.kind) {
    case 'person':
      return 'who';
    case 'place':
      return 'where';
    case 'ability':
      return 'may';
  }
}

/** Whether two people are one. */
export function samePerson(a: Person, b: Person): boolean {
  return a.kind === b.kind && a.name === b.name;
}

/** Whether two places are one. */
export function samePlace(a: Place, b: Place): boolean {
  return a.bucket === b.bucket && a.prefix === b.prefix;
}

/**
 * A rule with a chip put in a zone. A chip that does not fit the zone, or is
 * there already, changes nothing; an ability put in May leaves Never, and the
 * other way round - a rule says one of the two of an ability.
 */
export function putChip(rule: Rule, chip: Chip, zone: Zone): Rule {
  if (!fits(chip, zone)) {
    return rule;
  }
  switch (chip.kind) {
    case 'person':
      return rule.who.some((person) => samePerson(person, chip.person))
        ? rule
        : { ...rule, who: [...rule.who, chip.person] };
    case 'place':
      return rule.where.some((place) => samePlace(place, chip.place))
        ? rule
        : { ...rule, where: [...rule.where, chip.place] };
    case 'ability': {
      const other: Zone = zone === 'may' ? 'never' : 'may';
      const here = zone === 'may' ? rule.may : rule.never;
      const added = here.includes(chip.ability) ? here : [...here, chip.ability];
      const left = (other === 'may' ? rule.may : rule.never).filter((id) => id !== chip.ability);
      return zone === 'may' ? { ...rule, may: added, never: left } : { ...rule, never: added, may: left };
    }
  }
}

/** A rule without the i-th chip of a zone. */
export function takeChip(rule: Rule, zone: Zone, index: number): Rule {
  switch (zone) {
    case 'who':
      return { ...rule, who: rule.who.filter((_, i) => i !== index) };
    case 'where':
      return { ...rule, where: rule.where.filter((_, i) => i !== index) };
    case 'may':
      return { ...rule, may: rule.may.filter((_, i) => i !== index) };
    case 'never':
      return { ...rule, never: rule.never.filter((_, i) => i !== index) };
  }
}

/** A new rule of nothing. */
export function emptyRule(id: number): Rule {
  return { id, who: [], may: [], never: [], where: [] };
}

/** What a place is called in words: "bucket1", or "bucket1 under photos/". */
export function placeLabel(place: Place): string {
  return place.prefix === '' ? place.bucket : `${place.bucket} under ${place.prefix}`;
}

/** What a person is called in words: "auser", or "the group staff". */
export function personLabel(person: Person): string {
  return person.kind === 'user' ? person.name : `the group ${person.name}`;
}

/** A list in words: "a", "a and b", "a, b and c". */
export function listInWords(items: readonly string[]): string {
  if (items.length <= 1) {
    return items[0] ?? '';
  }
  return `${items.slice(0, -1).join(', ')} and ${items[items.length - 1] ?? ''}`;
}

/** A rule said in plain words. */
export function describeRule(rule: Rule): string {
  const who = rule.who.length === 0 ? 'Nobody yet' : listInWords(rule.who.map(personLabel));
  const where = rule.where.length === 0 ? 'nowhere yet' : listInWords(rule.where.map(placeLabel));
  const may = listInWords(rule.may.map((id) => abilityOf(id).phrase));
  const never = listInWords(rule.never.map((id) => abilityOf(id).phrase));
  const parts: string[] = [];
  if (rule.may.length > 0) {
    parts.push(`${who} may ${may} in ${where}`);
  }
  if (rule.never.length > 0) {
    parts.push(`${rule.may.length > 0 ? 'and may never' : `${who} may never`} ${never}${rule.may.length > 0 ? ' there' : ` in ${where}`}`);
  }
  if (parts.length === 0) {
    return `${who}: nothing is allowed or taken away yet.`;
  }
  const said = parts.join(', ');
  const rest = rule.may.length > 0 ? ' Nothing else is granted by this rule.' : ' This rule grants nothing; it only takes away.';
  return `${said}.${rest}`;
}

/** Whether a template has placeholders other than `{bucket}` and `{key}`. */
function onlyBucketAndKey(template: string): boolean {
  return (template.match(/\{[^{}]+\}/g) ?? []).every((placeholder) => placeholder === '{bucket}' || placeholder === '{key}');
}

/**
 * The resources an action is asked on at a place, from the templates of the
 * catalogue: `{bucket}` is the bucket, `{key}` the prefix and a star - every
 * key under it. A template of anything other than buckets and objects names
 * no place and is left out.
 */
export function resourcesAt(templates: readonly string[], place: Place): string[] {
  return templates
    .filter((template) => template.includes('{bucket}') && onlyBucketAndKey(template))
    .map((template) => template.replace('{bucket}', place.bucket).replace('{key}', `${place.prefix}*`));
}

/** The actions of abilities, each once, in the order the abilities name them. */
function actionsOf(ids: readonly AbilityId[]): string[] {
  const seen = new Set<string>();
  const actions: string[] = [];
  for (const id of ids) {
    for (const action of abilityOf(id).actions) {
      if (!seen.has(action)) {
        seen.add(action);
        actions.push(action);
      }
    }
  }
  return actions;
}

/**
 * The statements of one effect for a rule: its actions grouped by the
 * resources they are asked on, one statement for each group, in the order
 * the actions come.
 */
function statementsOf(
  effect: 'Allow' | 'Deny',
  ids: readonly AbilityId[],
  places: readonly Place[],
  catalogue: ComposeCatalogue,
  sid: string,
): Statement[] {
  const templates = new Map(catalogue.actions.map((action) => [action.name, action.resources]));
  const groups = new Map<string, { actions: string[]; resources: string[] }>();
  for (const action of actionsOf(ids)) {
    const resources: string[] = [];
    for (const place of places) {
      for (const resource of resourcesAt(templates.get(action) ?? [], place)) {
        if (!resources.includes(resource)) {
          resources.push(resource);
        }
      }
    }
    if (resources.length === 0) {
      continue;
    }
    const key = resources.join('\n');
    const group = groups.get(key);
    if (group === undefined) {
      groups.set(key, { actions: [action], resources });
    } else {
      group.actions.push(action);
    }
  }
  return [...groups.values()].map((group, i) => ({
    sid: `${sid}${effect}${String(i + 1)}`,
    effect,
    action: { form: 'list', values: group.actions },
    resource: { form: 'list', values: group.resources },
  }));
}

/**
 * The identity policy that rules come to: for each rule an Allow of what it
 * may do and a Deny of what it may never do, at its places. A Deny wins over
 * any Allow of any policy of the same person, so "never" holds even when
 * another role of theirs allows it.
 */
export function composeDocument(
  rules: readonly Rule[],
  catalogue: ComposeCatalogue,
  numberOf: (rule: Rule, index: number) => number = (_, index) => index + 1,
): PolicyModel {
  const statements: Statement[] = [];
  rules.forEach((rule, i) => {
    // Named by the rule's number on the screen, so that "Check it" names the rule it is.
    const sid = `Rule${String(numberOf(rule, i))}`;
    const may = rule.may.filter((id) => !rule.never.includes(id));
    statements.push(...statementsOf('Allow', may, rule.where, catalogue, sid));
    statements.push(...statementsOf('Deny', rule.never, rule.where, catalogue, sid));
  });
  return { kind: 'identity', version: catalogue.version, statements };
}

/** The rules that one set of people is given, as one policy and one role. */
export interface Audience {
  /** The same key for the same people, whatever their order. */
  key: string;
  who: Person[];
  rules: Rule[];
}

/** The key of a set of people. */
export function audienceKey(who: readonly Person[]): string {
  return [...new Set(who.map((person) => `${person.kind}:${person.name}`))].sort().join('\n');
}

/**
 * The rules by the people they are about, in the order the first rule of
 * each comes: rules about the same people come to one policy. A rule about
 * nobody is about no audience.
 */
export function audiencesOf(rules: readonly Rule[]): Audience[] {
  const audiences: Audience[] = [];
  for (const rule of rules) {
    if (rule.who.length === 0) {
      continue;
    }
    const key = audienceKey(rule.who);
    const audience = audiences.find((item) => item.key === key);
    if (audience === undefined) {
      audiences.push({ key, who: rule.who, rules: [rule] });
    } else {
      audience.rules.push(rule);
    }
  }
  return audiences;
}

/** The pattern of a name of a user, group, role or policy. */
const NAME = /^[A-Za-z0-9][A-Za-z0-9+=,.@_-]*$/;

/** Whether a name may be the name of a policy or a role. */
export function validName(name: string): boolean {
  return name.length >= 1 && name.length <= 64 && NAME.test(name);
}

/**
 * A name for the policy and role of an audience: its people and places,
 * joined by hyphens - "auser-bucket1" - cut to what a name may be.
 */
export function suggestName(audience: Audience): string {
  const people = audience.who.map((person) => person.name);
  const buckets: string[] = [];
  for (const rule of audience.rules) {
    for (const place of rule.where) {
      if (!buckets.includes(place.bucket)) {
        buckets.push(place.bucket);
      }
    }
  }
  const parts = [...people.slice(0, 2), ...buckets.slice(0, 2)];
  const joined = parts
    .join('-')
    .replace(/[^A-Za-z0-9+=,.@_-]/g, '-')
    .replace(/^[^A-Za-z0-9]+/, '')
    .slice(0, 64);
  return joined === '' ? 'composed-policy' : joined;
}

/** A name not among `taken`: the name itself, else with -2, -3 and so on, cut to what a name may be. */
export function uniqueName(name: string, taken: ReadonlySet<string>): string {
  if (!taken.has(name)) {
    return name;
  }
  for (let n = 2; ; n += 1) {
    const suffix = `-${String(n)}`;
    const candidate = `${name.slice(0, 64 - suffix.length)}${suffix}`;
    if (!taken.has(candidate)) {
      return candidate;
    }
  }
}

/** How much a piece of advice matters. */
export type AdviceLevel = 'missing' | 'warning' | 'tip';

/** What the composer says of a rule, and how to put it right when there is a way. */
export interface Advice {
  level: AdviceLevel;
  text: string;
  /** The change that puts it right, with what its button says. */
  fix?: { label: string; rule: Rule };
}

/** Whether a rule says something of an ability, in May or Never. */
function mentions(rule: Rule, id: AbilityId): boolean {
  return rule.may.includes(id) || rule.never.includes(id);
}

/**
 * What a rule lacks and what may surprise, given the abilities the node
 * offers. A rule with advice of the level `missing` is not applied. The
 * advice is about the words of the rule; what the policy allows is the
 * node's to say (`Check it`).
 */
export function advise(rule: Rule, offered: readonly Ability[]): Advice[] {
  const advice: Advice[] = [];
  const has = (id: AbilityId) => offered.some((ability) => ability.id === id);
  if (rule.who.length === 0) {
    advice.push({ level: 'missing', text: 'Who is this rule for? Drag a user or a group into Who.' });
  }
  if (rule.where.length === 0) {
    advice.push({ level: 'missing', text: 'Where does it hold? Drag a bucket into Where.' });
  }
  if (rule.may.length === 0 && rule.never.length === 0) {
    advice.push({ level: 'missing', text: 'What may they do? Drag an ability into May, or into Never to take it away.' });
  }
  for (const place of rule.where) {
    if (/[*?/]/.test(place.bucket) || place.bucket === '') {
      advice.push({
        level: 'missing',
        text: `${place.bucket === '' ? 'A place has no bucket' : `The bucket ${place.bucket} has a * , ? or /`}: name a bucket that is there.`,
      });
    }
    if (/[*?]/.test(place.prefix)) {
      advice.push({
        level: 'missing',
        text: `The prefix ${place.prefix} has a * or a ?, which a policy reads as a wildcard. Name the prefix as it is written.`,
      });
    }
  }
  if (rule.may.length === 0 && rule.never.length > 0) {
    advice.push({
      level: 'tip',
      text: 'With nothing in May this rule only takes away: it lets nobody do anything.',
    });
  }
  const usesObjects = rule.may.some((id) => id === 'read' || id === 'write' || id === 'delete');
  if (usesObjects && !mentions(rule, 'list') && has('list')) {
    advice.push({
      level: 'tip',
      text: 'To browse the bucket - in the console or with a tool such as aws s3 ls - they also need to list what is in it.',
      fix: { label: 'Add List contents', rule: putChip(rule, { kind: 'ability', ability: 'list' }, 'may') },
    });
  }
  if (rule.may.includes('create-sub-buckets') && !usesObjects && !mentions(rule, 'list') && has('list')) {
    advice.push({
      level: 'tip',
      text: 'To find the bucket in their list of buckets, and see what they make in it, they also need to list what is in it.',
      fix: { label: 'Add List contents', rule: putChip(rule, { kind: 'ability', ability: 'list' }, 'may') },
    });
  }
  if (rule.may.includes('write') && !mentions(rule, 'delete') && has('delete')) {
    advice.push({
      level: 'tip',
      text: 'Writing does not let them delete. To be sure that no other role of theirs lets them, put Delete objects in Never.',
      fix: { label: 'Never delete', rule: putChip(rule, { kind: 'ability', ability: 'delete' }, 'never') },
    });
  }
  if (rule.may.includes('write') && rule.never.includes('delete')) {
    advice.push({
      level: 'warning',
      text: 'Writing an object under a name that is taken replaces it, and Never delete does not stop that. Turn on versioning for the bucket to keep what is replaced.',
    });
  }
  if (rule.may.includes('create-sub-buckets')) {
    advice.push({
      level: 'warning',
      text: 'Creating a sub-bucket sets its policy too, and that policy can let other people into that part of the bucket.',
    });
  }
  const atPrefix = rule.where.filter((place) => place.prefix !== '');
  if (atPrefix.length > 0) {
    const wide = (id: AbilityId) => id !== 'list' && offered.find((ability) => ability.id === id)?.bucketWide === true;
    for (const id of rule.may.filter(wide)) {
      advice.push({
        level: 'missing',
        text: `${abilityOf(id).label} is granted on a whole bucket, not on a prefix: at ${listInWords(atPrefix.map(placeLabel))} it would reach all of ${listInWords([...new Set(atPrefix.map((place) => place.bucket))])}. Put the bucket itself in Where, or take ${abilityOf(id).label} out.`,
      });
    }
    for (const id of rule.never.filter((item) => item === 'list' || wide(item))) {
      advice.push({
        level: 'warning',
        text: `Never ${abilityOf(id).label.toLowerCase()} covers the whole bucket, not only the prefix.`,
      });
    }
  }
  if (rule.may.includes('list') && rule.where.some((place) => place.prefix !== '')) {
    advice.push({
      level: 'warning',
      text: 'Listing is granted on the whole bucket: the names of objects outside the prefix can be listed too.',
    });
  }
  if (rule.may.includes('bucket-policy')) {
    advice.push({
      level: 'warning',
      text: "Whoever manages a bucket's policy can let anyone in, themselves included.",
    });
  }
  return advice;
}

/** Whether a rule may be applied: nothing it needs is missing. */
export function complete(rule: Rule, offered: readonly Ability[]): boolean {
  return !advise(rule, offered).some((advice) => advice.level === 'missing');
}

/** One question "Check it" asks the node, and what the rule meant. */
export interface Probe {
  user: string;
  ability: AbilityId;
  action: string;
  place: Place;
  /** The bucket and, for an action on objects, a key at the place. */
  bucket: string;
  key?: string;
  /** What the rule meant: May is allowed, Never is refused. */
  expected: 'allowed' | 'refused';
}

/** The key "Check it" asks about at a place: an object that could be there. */
export function sampleKey(place: Place): string {
  return `${place.prefix}example-object`;
}

/**
 * The questions that check rules: for each user (a group is not asked
 * about), each place and each action of each ability in May and in Never.
 * An action asked on objects is asked of a key at the place.
 */
export function probesOf(rules: readonly Rule[], catalogue: ComposeCatalogue): Probe[] {
  const templates = new Map(catalogue.actions.map((action) => [action.name, action.resources]));
  const probes: Probe[] = [];
  for (const rule of rules) {
    const users = rule.who.filter((person) => person.kind === 'user').map((person) => person.name);
    const asked: [AbilityId, 'allowed' | 'refused'][] = [
      ...rule.may.filter((id) => !rule.never.includes(id)).map((id): [AbilityId, 'allowed'] => [id, 'allowed']),
      ...rule.never.map((id): [AbilityId, 'refused'] => [id, 'refused']),
    ];
    for (const user of users) {
      for (const place of rule.where) {
        for (const [ability, expected] of asked) {
          for (const action of abilityOf(ability).actions) {
            const onObjects = (templates.get(action) ?? []).some((template) => template.includes('{key}'));
            probes.push({
              user,
              ability,
              action,
              place,
              bucket: place.bucket,
              key: onObjects ? sampleKey(place) : undefined,
              expected,
            });
          }
        }
      }
    }
  }
  return probes;
}
