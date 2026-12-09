import { abilityOf, type Ability, type AbilityId, type Person, type Place } from './compose';

// The composer's sentence helper (PLAN Goal Q): a request in plain words -
// "auser can read, write and create sub-buckets but not delete in bucket1" -
// read into the parts of a rule, with the names the console knows. It is a
// reading of words, nothing more, and it errs towards making no rule: a
// sentence it cannot read for certain - a negation that took nothing away, a
// place or person that is negated, two rules in one sentence, a name that is
// also one of its words - makes none and says why. What it made is shown to
// be changed before anything is made of it, and every word it did not know
// is said.

/** The names the console knows, to find in a sentence. */
export interface KnownNames {
  users: readonly string[];
  groups: readonly string[];
  buckets: readonly string[];
}

/** What a sentence was read as. */
export interface Intent {
  who: Person[];
  may: AbilityId[];
  never: AbilityId[];
  where: Place[];
  /** The words it did not know: a sentence with any is refused. */
  unknown: string[];
  /** Abilities asked for that the node does not offer: left out of the rule, which is still made. */
  notOffered: string[];
  /** Why no rule is made of the sentence, when none is. */
  refused?: string;
}

/** Words that take away what follows them in the same part of a sentence. */
const NEGATIONS = new Set([
  'not', 'no', 'never', 'except', 'without', 'nor', 'deny', 'denied', 'denies', 'forbid', 'forbidden', 'forbids',
  'prevent', 'prevented', 'prevents', 'refuse', 'refused', 'refuses', 'block', 'blocked', 'blocks', 'disallow',
  'disallowed', 'disallows', 'cannot', 'unable', 'neither', 'stop', 'stopped', 'besides', 'excluding', 'exclude',
  'excludes',
]);
/** Words after which "but" means "except": "all but delete". */
const ALL_WORDS = new Set(['all', 'everything', 'anything', 'nothing', 'every', 'any']);
/** Words that end a part of a sentence: what was taken away before them is not after. */
const CLAUSE_ENDS = new Set(['but', 'however', 'whereas', 'while', 'although']);
/** Words that say what is allowed; they never undo a negation before them in the same part. */
const POSITIVES = new Set(['can', 'may', 'allow', 'allowed', 'allows', 'let', 'lets', 'able', 'grant', 'granted', 'give']);

/** The words for each ability of objects, by the ability. */
const VERBS: readonly [AbilityId, readonly string[]][] = [
  ['list', ['list', 'browse', 'ls', 'see', 'show']],
  ['read', ['read', 'get', 'download', 'view', 'open', 'fetch']],
  // Not "copy": copying out of a bucket is reading it, into one writing - the word alone does not say which.
  ['write', ['write', 'upload', 'put', 'store', 'save', 'overwrite']],
  ['delete', ['delete', 'remove', 'erase', 'rm', 'destroy']],
  ['tag', ['tag']],
];

/** The only words a verb and its noun may have between them: "remove the old tags". */
const NOUN_SKIP = new Set(['the', 'a', 'an', 'old', 'older', 'previous', 'all', 'any', 'their', 'its', 'his', 'her', 'some', 'these', 'those']);
/** Between a verb and tags or versions, what they are of is skipped too: "delete object tags" is tagging. */
const TAG_SKIP = new Set([...NOUN_SKIP, 'object', 'objects', 'file', 'files', 'content', 'contents', 'data', 'subbucket']);
/** Words that put a noun after them in a place, not as what is done: "delete objects in folders". */
const PREPOSITIONS = new Set(['in', 'inside', 'within', 'on', 'from', 'into', 'of', 'under', 'at', 'to', 'out']);

/** Words that name what an ability is about, which a verb before them is about too: "delete tags" is tagging. */
const TAG_WORDS = new Set(['tags', 'tagging']);
const VERSION_WORDS = new Set(['versions', 'version', 'history']);

/** Words that make something: of a sub-bucket only - alone they say too little. */
const MAKERS = new Set(['create', 'make', 'add', 'new', 'register']);

/** What a verb before "sub-bucket" makes of it. */
const SUB_BUCKET_VERBS: Partial<Record<AbilityId | 'make', AbilityId>> = {
  make: 'create-sub-buckets',
  delete: 'delete-sub-buckets',
  read: 'see-sub-buckets',
  list: 'see-sub-buckets',
};

/** Words of no account. */
const FILLER = new Set([
  'a', 'an', 'the', 'and', 'or', 'only', 'objects', 'object', 'files', 'file', 'contents', 'content', 'them', 'it', 'its',
  'their', 'his', 'her', 'there', 'any', 'all', 'called', 'named', 'should', 'would', 'must', 'shall', 'will', 'be',
  'to', 'do', 'want', 'i', 'we', 'user', 'users', 'group', 'groups', 'bucket', 'buckets', 'in', 'on', 'for', 'of',
  'from', 'within', 'inside', 'what', 'is', 'are', 'also', 'just', 'data', 'policy', 'build', 'where', 'who', 'with',
  'that', 'this', 'these', 'those', 'into', 'at', 'anything', 'something', 'thing', 'things', 'ever', 'so', 'please',
  'need', 'needs', 'like', 'own', 'they', 'he', 'she', 'has', 'have', 'having', 'been', 'being', 'was', 'were', 'up',
  'out', 'manage', 'change', 'old', 'older', 'previous', 'members', 'member', 'person', 'people', 'access', 'rule', 'either', 'well', 'as',
]);

/** One word of a sentence, or a mark that ends a part of it. */
type Token = { kind: 'word'; text: string } | { kind: 'mark' } | { kind: 'comma' };

function tokensOf(sentence: string): Token[] {
  const spelled = sentence
    .replace(/[’`]/g, "'")
    .replace(
      /\b(can't|cant|cannot|can not|won't|wont|must not|mustn't|shouldn't|should not|don't|dont|do not|doesn't|does not|isn't|is not|aren't|are not|wasn't|weren't|no longer)\b/gi,
      ' not ',
    )
    .replace(/\b(other than|apart from|aside from|with the exception of)\b/gi, ' except ')
    .replace(/\b(as well as|along with|together with)\b/gi, ' and ')
    .replace(/\bsub[\s-]?buckets?\b/gi, ' subbucket ')
    .replace(/\bfolders?\b/gi, ' subbucket ');
  const tokens: Token[] = [];
  for (const match of spelled.matchAll(/[A-Za-z0-9][A-Za-z0-9+=.@_/-]*|[;:!?,]/g)) {
    const text = match[0];
    if (text === ',') {
      tokens.push({ kind: 'comma' });
      continue;
    }
    if (/^[;:!?]$/.test(text)) {
      tokens.push({ kind: 'mark' });
      continue;
    }
    // A full stop that ends a sentence is not part of a name.
    const word = text.replace(/[.]+$/, '');
    if (word !== '') {
      tokens.push({ kind: 'word', text: word });
    }
    if (word !== text) {
      tokens.push({ kind: 'mark' });
    }
  }
  return tokens;
}

/** A name of a list as it is written there: exactly, else by case. */
function findName(names: readonly string[], word: string): string | undefined {
  return names.find((name) => name === word) ?? names.find((name) => name.toLowerCase() === word.toLowerCase());
}

/** A word as a place: a known bucket, or a known bucket and a prefix after a slash. */
function placeOf(word: string, buckets: readonly string[]): Place | undefined {
  const slash = word.indexOf('/');
  const bucket = findName(buckets, slash < 0 ? word : word.slice(0, slash));
  if (bucket === undefined) {
    return undefined;
  }
  if (slash < 0) {
    return { bucket, prefix: '' };
  }
  const prefix = word.slice(slash + 1);
  return { bucket, prefix: prefix === '' || prefix.endsWith('/') ? prefix : `${prefix}/` };
}

function verbOf(lower: string): AbilityId | undefined {
  return VERBS.find(([, words]) => words.includes(lower))?.[0];
}

/** Whether a word is one the helper reads as more than a name. */
function isKeyword(lower: string): boolean {
  return (
    NEGATIONS.has(lower) ||
    POSITIVES.has(lower) ||
    CLAUSE_ENDS.has(lower) ||
    MAKERS.has(lower) ||
    verbOf(lower) !== undefined ||
    lower === 'subbucket'
  );
}

/** What one word gave: an ability, taken away or not, and where in the sentence. */
interface Found {
  ability: AbilityId | 'make';
  negated: boolean;
  at: number;
  /** Joined to a noun already ("create sub-buckets"): not a verb a later noun could take. */
  joined?: boolean;
}

/**
 * Reads a sentence into the parts of a rule. What follows a word such as
 * "not", "never", "cannot" or "forbidden" goes to Never until the part of
 * the sentence ends (at "but", ";" or a full stop); "can", "allowed" and
 * "let" never undo it. "create" before "sub-bucket" is creating
 * sub-buckets; alone it says too little and is not read. Names are found
 * among those the console knows. A sentence that cannot be read for
 * certain is `refused`, with the reason, and no rule is to be made of it.
 */
export function readIntent(sentence: string, known: KnownNames, offered: readonly Ability[]): Intent {
  const intent: Intent = { who: [], may: [], never: [], where: [], unknown: [], notOffered: [] };
  const offeredIds = new Set(offered.map((ability) => ability.id));
  const tokens = tokensOf(sentence);
  const found: Found[] = [];
  let negated = false;
  let negations = 0;
  // Whether an ability was named since the negation began: "not in bucket2" negates a place.
  let verbSinceNegation = false;
  // Where in the sentence abilities and places were named: abilities between places tie them to places.
  const abilityAt: number[] = [];
  const placeAt: number[] = [];
  let previous = '';
  const refuse = (why: string) => {
    intent.refused ??= why;
  };
  const unknown = (text: string) => {
    if (!intent.unknown.includes(text)) {
      intent.unknown.push(text);
    }
  };
  const endClause = () => {
    negated = false;
    verbSinceNegation = false;
  };

  /** Whether the tokens strictly between two places are all words of a set. */
  const onlyBetween = (from: number, to: number, words: ReadonlySet<string>): boolean => {
    for (let i = from + 1; i < to; i += 1) {
      const between = tokens[i];
      if (between?.kind !== 'word' || !words.has(between.text.toLowerCase())) {
        return false;
      }
    }
    return true;
  };
  /** The ability just before `at` with only articles and the like between: the verb of a noun. */
  const verbBefore = (at: number, skip: ReadonlySet<string> = NOUN_SKIP): Found | undefined => {
    const last = found.at(-1);
    return last !== undefined && onlyBetween(last.at, at, skip) ? last : undefined;
  };
  /**
   * Why a noun (sub-bucket, tags, versions) cannot be read for certain: it
   * follows a preposition ("in folders"), or a list of verbs ("view and
   * remove folders") of which only the last would be joined to it.
   */
  const nounDoubt = (at: number, verb: Found | undefined, skip: ReadonlySet<string> = NOUN_SKIP): string | undefined => {
    let i = at - 1;
    while (i >= 0 && tokens[i]?.kind === 'word' && skip.has((tokens[i] as { text: string }).text.toLowerCase())) {
      i -= 1;
    }
    const before = tokens[i];
    if (before?.kind === 'word' && PREPOSITIONS.has(before.text.toLowerCase())) {
      return `"${(tokens[at] as { text: string }).text}" comes after "${before.text}": say what they may do with them as its own ability, or drag it in.`;
    }
    const earlier = found.at(-2);
    const commas = (from: number, to: number) => {
      for (let j = from + 1; j < to; j += 1) {
        if (tokens[j]?.kind !== 'comma') {
          return false;
        }
      }
      return to - from > 1;
    };
    // "view and remove folders" shares the noun; "read, write, create sub-buckets" lists three, the last of which
    // ("create") means nothing without it. Anything else before a noun is not read for certain.
    // The whole list of verbs before the noun, each joined to the next by commas, "and" or "or".
    const list: Found[] = [];
    if (verb !== undefined) {
      let next = verb;
      for (let k = found.length - 2; k >= 0; k -= 1) {
        const item = found[k] as Found;
        if (item.joined === true || !(commas(item.at, next.at) || onlyBetween(item.at, next.at, new Set(['and', 'or'])))) {
          break;
        }
        list.push(item);
        next = item;
      }
    }
    const byCommas = earlier !== undefined && verb !== undefined && commas(earlier.at, verb.at);
    // A delete verb in the list may be about the noun too ("remove, add sub-buckets"): never read as deleting objects.
    const listed =
      list.length > 0 &&
      !(byCommas && verb?.ability === 'make' && !list.some((item) => item.ability === 'delete'));
    if (listed) {
      return `Several things to do are named before "${(tokens[at] as { text: string }).text}": name each with what it is about, or drag them in.`;
    }
    return undefined;
  };

  tokens.forEach((token, at) => {
    if (token.kind === 'mark') {
      endClause();
      return;
    }
    if (token.kind === 'comma') {
      return;
    }
    const word = token.text;
    const lower = word.toLowerCase();
    const before = previous;
    previous = lower;
    const user = findName(known.users, word);
    const group = findName(known.groups, word);
    const place = placeOf(word, known.buckets);
    if ((user !== undefined || group !== undefined || place !== undefined) && isKeyword(lower)) {
      refuse(`"${word}" is a name here and also a word the helper reads. Drag it into the rule instead.`);
      return;
    }
    if (user !== undefined && group !== undefined) {
      refuse(`"${word}" is the name of a user and of a group. Drag the one you mean into the rule instead.`);
      return;
    }
    if (user !== undefined || group !== undefined) {
      if (negated && !verbSinceNegation) {
        refuse(`"${word}" is named after a word that takes away. Say who the rule is for; anyone left out of it is not given it.`);
        return;
      }
      if (found.length > 0) {
        refuse(`"${word}" is named after what they may do. Say who first, then what and where - one rule at a time.`);
        return;
      }
      const person: Person = user !== undefined ? { kind: 'user', name: user } : { kind: 'group', name: group ?? word };
      if (!intent.who.some((item) => item.kind === person.kind && item.name === person.name)) {
        intent.who.push(person);
      }
      return;
    }
    if (place !== undefined) {
      if (negated && !verbSinceNegation) {
        refuse(`"${word}" is named after a word that takes away. A rule holds only in the places it names: leave ${place.bucket} out, or say what they may never do there.`);
        return;
      }
      placeAt.push(at);
      if (!intent.where.some((item) => item.bucket === place.bucket && item.prefix === place.prefix)) {
        intent.where.push(place);
      }
      return;
    }
    if (NEGATIONS.has(lower)) {
      negated = true;
      negations += 1;
      verbSinceNegation = false;
      return;
    }
    if (lower === 'but' && ALL_WORDS.has(before)) {
      // "all but delete" is everything except: a rule names what it allows.
      refuse('A rule names what they may do; "all but" is not one. Name what they may do, and put what they may not in Never.');
      negated = true;
      negations += 1;
      verbSinceNegation = false;
      return;
    }
    if (CLAUSE_ENDS.has(lower)) {
      endClause();
      return;
    }
    if (POSITIVES.has(lower) || FILLER.has(lower)) {
      return;
    }
    if (lower === 'subbucket') {
      const verb = verbBefore(at);
      const doubt = nounDoubt(at, verb);
      if (doubt !== undefined) {
        refuse(doubt);
        return;
      }
      const after = tokens[at + 1];
      if (verb === undefined && after?.kind === 'word' && (verbOf(after.text.toLowerCase()) !== undefined || MAKERS.has(after.text.toLowerCase()))) {
        refuse(`"${word}" comes before what is done with it: say the verb first, or drag it in.`);
        return;
      }
      const ability = verb === undefined ? 'see-sub-buckets' : SUB_BUCKET_VERBS[verb.ability];
      if (ability === undefined) {
        unknown(word);
        return;
      }
      if (verb !== undefined) {
        found.pop();
      }
      found.push({ ability, negated: verb?.negated ?? negated, at, joined: true });
      verbSinceNegation = true;
      abilityAt.push(at);
      return;
    }
    // "tag" after a verb is the noun: "delete a tag" is tagging, never deleting objects.
    if (TAG_WORDS.has(lower) || VERSION_WORDS.has(lower) || (lower === 'tag' && verbBefore(at, TAG_SKIP) !== undefined)) {
      // A verb just before is about them, not about objects: "delete tags", "read old versions".
      const verb = verbBefore(at, TAG_SKIP);
      const doubt = nounDoubt(at, verb, TAG_SKIP);
      if (doubt !== undefined) {
        refuse(doubt);
        return;
      }
      if (verb === undefined && negated && !verbSinceNegation) {
        refuse(`"${word}" is named after a word that takes away, with nothing to do with them. Say what they may never do with them, or drag it in.`);
        return;
      }
      if (verb !== undefined) {
        found.pop();
      }
      if (VERSION_WORDS.has(lower) && verb !== undefined && verb.ability !== 'read' && verb.ability !== 'list') {
        refuse(`Only reading old ${word} is an ability here (Read old versions); deleting a version is Delete objects. Say which, or drag it in.`);
        return;
      }
      if (verb === undefined) {
        // "tags delete": a noun with its verb after it is not read.
        const after = tokens[at + 1];
        if (after?.kind === 'word' && (verbOf(after.text.toLowerCase()) !== undefined || MAKERS.has(after.text.toLowerCase()))) {
          refuse(`"${word}" comes before what is done with it: say the verb first, or drag it in.`);
          return;
        }
      }
      found.push({ ability: VERSION_WORDS.has(lower) ? 'versions' : 'tag', negated: verb?.negated ?? negated, at, joined: true });
      verbSinceNegation = true;
      abilityAt.push(at);
      return;
    }
    if (MAKERS.has(lower)) {
      found.push({ ability: 'make', negated, at });
      verbSinceNegation = true;
      abilityAt.push(at);
      return;
    }
    const verb = verbOf(lower);
    if (verb !== undefined) {
      found.push({ ability: verb, negated, at });
      verbSinceNegation = true;
      abilityAt.push(at);
      return;
    }
    unknown(word);
  });

  for (const { ability, negated: never } of found) {
    if (ability === 'make') {
      unknown('create');
      continue;
    }
    if (!offeredIds.has(ability)) {
      if (!intent.notOffered.includes(abilityOf(ability).label)) {
        intent.notOffered.push(abilityOf(ability).label);
      }
      continue;
    }
    if (never) {
      if (!intent.never.includes(ability)) {
        intent.never.push(ability);
      }
      intent.may = intent.may.filter((id) => id !== ability);
    } else if (!intent.never.includes(ability) && !intent.may.includes(ability)) {
      intent.may.push(ability);
    }
  }
  if (placeAt.length > 1 && abilityAt.length > 0) {
    // Places all before or all after what they may do are one set of places; between, they are two rules.
    const first = Math.min(...placeAt);
    const last = Math.max(...placeAt);
    if (!abilityAt.every((at) => at < first) && !abilityAt.every((at) => at > last)) {
      refuse('That ties some of what they may do to one place and some to another. Say one rule at a time, for one set of places.');
    }
  }
  if (intent.unknown.length > 0) {
    // A word not understood may carry the meaning ("delete nothing", "besides"): no rule is made.
    refuse(
      `These words were not understood: ${intent.unknown.join(', ')}. Say it with the names and abilities shown here${intent.unknown.includes('create') ? ' ("create sub-buckets", or Write objects for objects)' : ''}, or drag them in.`,
    );
  }
  if (negations > 0 && intent.never.length === 0) {
    refuse('Something is to be taken away, but it is not clear what. Say what they may never do, such as "never delete".');
  }
  return intent;
}
