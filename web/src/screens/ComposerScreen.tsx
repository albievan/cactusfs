import { useCallback, useEffect, useMemo, useRef, useState, type DragEvent, type FormEvent, type ReactNode } from 'react';

import { api, unwrap, type AccessExplanation, type PolicyCatalogue } from '../api/client';
import {
  abilityOf,
  advise,
  audienceKey,
  audiencesOf,
  complete,
  composeDocument,
  describeRule,
  emptyRule,
  fits,
  listInWords,
  offeredAbilities,
  parseChip,
  personLabel,
  placeLabel,
  probesOf,
  putChip,
  sampleKey,
  samePerson,
  samePlace,
  suggestName,
  takeChip,
  uniqueName,
  validName,
  zoneOf,
  type Ability,
  type Advice,
  type Audience,
  type Chip,
  type Person,
  type Place,
  type Probe,
  type Rule,
  type Zone,
} from '../policy/compose';
import { readIntent } from '../policy/intent';
import { writePolicy } from '../policy/write';
import { routeHref } from '../router';
import { typedPolicy } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { requireValidAtSave, usePolicyTools, usePolicyValidation, type PolicyTools } from '../ui/policyHooks';
import { ProblemNotice } from '../ui/ProblemNotice';
import { reasonOf } from '../ui/reason';
import { atVersion, ifMatch } from '../ui/version';

// The policy composer (PLAN Goal Q): rules made by dragging people, places
// and abilities into them - or by picking a chip and then where it goes, by
// keyboard or touch - and by a sentence in plain words. Each rule is said
// back in words, with advice. What the rules come to is an ordinary identity
// policy, checked by the node as it is composed; applying it is the same
// requests as by hand, shown first; "Check it" asks the node what it decides.
// The console decides nothing (ADR-0032).

/** The type a chip is dragged as. */
export const CHIP_TYPE = 'application/x-cactusfs-chip';

/** The most questions "Check it" asks at once. */
export const MOST_PROBES = 200;

const ZONES: readonly { zone: Zone; label: string; hint: string }[] = [
  { zone: 'who', label: 'Who', hint: 'users and groups' },
  { zone: 'may', label: 'May', hint: 'what they may do' },
  { zone: 'never', label: 'Never', hint: 'what they may never do, whatever else allows it' },
  { zone: 'where', label: 'Where', hint: 'buckets, or a prefix of one' },
];

function loadUsers(signal: AbortSignal) {
  return unwrap(api.GET('/users', { signal }));
}

function loadGroups(signal: AbortSignal) {
  return unwrap(api.GET('/groups', { signal }));
}

async function loadBuckets(signal: AbortSignal): Promise<string[]> {
  const buckets = await unwrap(api.GET('/buckets', { signal }));
  return buckets.map((bucket) => bucket.name);
}

/** What a chip says, and its icon. */
function chipFace(chip: Chip): { label: string; icon: string } {
  switch (chip.kind) {
    case 'person':
      return { label: chip.person.name, icon: chip.person.kind === 'user' ? 'bi-person' : 'bi-people' };
    case 'place':
      return { label: placeLabel(chip.place), icon: chip.place.prefix === '' ? 'bi-bucket' : 'bi-folder' };
    case 'ability': {
      const ability = abilityOf(chip.ability);
      return { label: ability.label, icon: ability.icon };
    }
  }
}

function sameChip(a: Chip | null, b: Chip): boolean {
  return a !== null && JSON.stringify(a) === JSON.stringify(b);
}

/** The chip a drag carries, if it is one. */
function chipOf(event: DragEvent): Chip | undefined {
  return parseChip(event.dataTransfer.getData(CHIP_TYPE));
}

/**
 * What was applied of a set of rules: the policy and role (one name), whom
 * the role was given, and what was sent. Kept as each step is done, so that
 * an apply that stopped half way goes on from where it stopped, and a change
 * of the people takes the role from those who left.
 */
export interface Applied {
  name: string;
  /** The rules it was made of, by ID: the audience on the screen with any of them is its successor. */
  ruleIds: number[];
  policyMade: boolean;
  roleMade: boolean;
  /** Who holds the role now, as far as the composer gave it. */
  given: Person[];
  /** The text and rules of the last apply that finished; undefined until one has. */
  text?: string;
  rules?: Rule[];
}

/** Builds policies by dragging what is to be controlled into rules, with help. */
export function ComposerScreen() {
  // The buckets are listed here, with their error, not by the tools.
  const tools = usePolicyTools(false);
  const { want } = tools;
  useEffect(() => {
    want();
  }, [want]);
  const users = useLoad(loadUsers);
  const groups = useLoad(loadGroups);
  const bucketList = useLoad(loadBuckets);
  const catalogue = tools.catalogue.status === 'ready' ? tools.catalogue.catalogue : undefined;
  const offered = useMemo(() => (catalogue === undefined ? [] : offeredAbilities(catalogue)), [catalogue]);

  const [rules, setRules] = useState<Rule[]>(() => [emptyRule(1)]);
  const nextId = useRef(2);
  const [picked, setPicked] = useState<Chip | null>(null);
  const [dragging, setDragging] = useState<Chip | null>(null);
  const [said, setSaid] = useState('');
  const [prefixes, setPrefixes] = useState<Place[]>([]);
  const [applied, setApplied] = useState<Applied[]>([]);
  // The rule whose heading takes the focus next: the control that had it is gone.
  const [focusRule, setFocusRule] = useState<number | null>(null);

  const userNames = useMemo(() => (users.data ?? []).map((user) => user.name), [users.data]);
  const groupNames = useMemo(() => (groups.data ?? []).map((group) => group.name), [groups.data]);
  const buckets = useMemo(() => bucketList.data ?? [], [bucketList.data]);

  /** Whether a chip is one of the trays: a drop of anything else puts nothing in a rule. */
  const inTrays = (chip: Chip): boolean => {
    switch (chip.kind) {
      case 'person':
        return (chip.person.kind === 'user' ? userNames : groupNames).includes(chip.person.name);
      case 'place':
        return buckets.includes(chip.place.bucket) && (chip.place.prefix === '' || prefixes.some((place) => samePlace(place, chip.place)));
      case 'ability':
        return offered.some((ability) => ability.id === chip.ability);
    }
  };

  const ruleNumber = (id: number) => rules.findIndex((rule) => rule.id === id) + 1;

  const put = (id: number, chip: Chip, zone: Zone) => {
    setPicked(null);
    setDragging(null);
    if (!inTrays(chip)) {
      setSaid('That is not one of the chips here, so it was not put in.');
      return;
    }
    setRules((all) => all.map((rule) => (rule.id === id ? putChip(rule, chip, zone) : rule)));
    setFocusRule(id);
    setSaid(`Put ${chipFace(chip).label} in ${ZONES.find((item) => item.zone === zone)?.label ?? zone} of rule ${String(ruleNumber(id))}.`);
  };

  const take = (id: number, zone: Zone, index: number, label: string) => {
    setRules((all) => all.map((rule) => (rule.id === id ? takeChip(rule, zone, index) : rule)));
    setFocusRule(id);
    setSaid(`Took ${label} out of rule ${String(ruleNumber(id))}.`);
  };

  const addRule = (chip?: Chip) => {
    setPicked(null);
    setDragging(null);
    if (chip !== undefined && !inTrays(chip)) {
      setSaid('That is not one of the chips here, so no rule was started.');
      return;
    }
    const id = nextId.current;
    nextId.current += 1;
    const rule = chip === undefined ? emptyRule(id) : putChip(emptyRule(id), chip, zoneOf(chip));
    setRules((all) => [...all, rule]);
    setFocusRule(id);
    setSaid(chip === undefined ? 'Started a new rule.' : `Started a new rule with ${chipFace(chip).label}.`);
  };

  const replace = (id: number, rule: Rule, what: string) => {
    setRules((all) => all.map((item) => (item.id === id ? rule : item)));
    setFocusRule(id);
    setSaid(what);
  };

  const removeRule = (id: number) => {
    const number = ruleNumber(id);
    const left = rules.filter((rule) => rule.id !== id);
    setRules(left);
    setFocusRule(left[Math.max(0, number - 2)]?.id ?? null);
    setSaid(`Removed rule ${String(number)}.`);
  };

  const pick = (chip: Chip) => {
    const same = sameChip(picked, chip);
    setPicked(same ? null : chip);
    setSaid(same ? 'Put back.' : `Picked ${chipFace(chip).label}: choose where it goes.`);
  };

  const fromWords = (intent: Rule): number => {
    // A prefix said in words joins the tray, as one added there would.
    const said = intent.where.filter((place) => place.prefix !== '');
    if (said.length > 0) {
      setPrefixes((all) => [...all, ...said.filter((place) => !all.some((item) => samePlace(item, place)))]);
    }
    // An empty first rule is filled, not left behind.
    const first = rules[0];
    if (rules.length === 1 && first !== undefined && JSON.stringify({ ...first, id: 0 }) === JSON.stringify(emptyRule(0))) {
      setRules([{ ...intent, id: first.id }]);
      setFocusRule(first.id);
      return 1;
    }
    const id = nextId.current;
    nextId.current += 1;
    setRules((all) => [...all, { ...intent, id }]);
    setFocusRule(id);
    return rules.length + 1;
  };

  const record = useCallback((name: string, change: (was: Applied | undefined) => Applied | undefined) => {
    setApplied((all) => {
      const was = all.find((item) => item.name === name);
      const next = change(was);
      const others = all.filter((item) => item.name !== name);
      return next === undefined ? others : [...others, next];
    });
  }, []);

  const chipProps = { picked, onPick: pick, onDrag: setDragging };

  if (tools.catalogue.status === 'unavailable') {
    return (
      <>
        <h1>Policy composer</h1>
        <div className="alert alert-warning" role="alert">
          {tools.catalogue.notice} The composer needs the node&apos;s catalogue of what a policy can say; policies can
          still be written as JSON on the <a href={routeHref(['policies'])}>Policies</a> screen.
        </div>
      </>
    );
  }

  return (
    <>
      <h1>Policy composer</h1>
      <p className="form-hint">
        Drag who, what and where into a rule - or pick a chip and choose where it goes, or say what you want in your
        own words. The console says each rule back, names what is missing, and shows the policy it comes to, which the
        node checks as you go. Nothing is changed until you apply it.{' '}
        <a href={routeHref(['policies'])}>Back to the policies</a>
      </p>
      <p className="visually-hidden" role="status" aria-live="polite">
        {said}
      </p>

      {catalogue === undefined ? (
        <Loading />
      ) : (
        <>
          <IntentHelper known={{ users: userNames, groups: groupNames, buckets }} offered={offered} onRule={fromWords} />

          <div className="composer">
            <section className="composer-trays card card-body" aria-labelledby="composer-trays">
              <h2 id="composer-trays">What you can control</h2>
              <Tray title="People" error={users.error ?? groups.error} loading={users.loading || groups.loading}>
                {(users.data ?? []).map((user) => (
                  <ChipButton key={`u-${user.name}`} chip={{ kind: 'person', person: { kind: 'user', name: user.name } }} {...chipProps} />
                ))}
                {(groups.data ?? []).map((group) => (
                  <ChipButton
                    key={`g-${group.name}`}
                    chip={{ kind: 'person', person: { kind: 'group', name: group.name } }}
                    {...chipProps}
                  />
                ))}
              </Tray>
              <Tray title="Places" error={bucketList.error} loading={bucketList.loading}>
                {buckets.map((bucket) => (
                  <ChipButton key={`b-${bucket}`} chip={{ kind: 'place', place: { bucket, prefix: '' } }} {...chipProps} />
                ))}
                {prefixes.map((place) => (
                  <ChipButton key={`p-${place.bucket}/${place.prefix}`} chip={{ kind: 'place', place }} {...chipProps} />
                ))}
              </Tray>
              {buckets.length === 0 ? null : (
                <PrefixForm
                  buckets={buckets}
                  onAdd={(place) => {
                    setPrefixes((all) => (all.some((item) => samePlace(item, place)) ? all : [...all, place]));
                    setSaid(`Added the place ${placeLabel(place)} to the tray.`);
                  }}
                />
              )}
              <Tray title="Abilities">
                {offered.map((ability) => (
                  <ChipButton key={ability.id} chip={{ kind: 'ability', ability: ability.id }} {...chipProps} />
                ))}
              </Tray>
            </section>

            <section className="composer-rules" aria-labelledby="composer-rules">
              <h2 id="composer-rules">Rules</h2>
              {rules.map((rule, i) => (
                <RuleCard
                  key={rule.id}
                  rule={rule}
                  number={i + 1}
                  offered={offered}
                  picked={picked}
                  dragging={dragging}
                  removable={rules.length > 1}
                  focus={focusRule === rule.id}
                  onFocused={() => {
                    setFocusRule(null);
                  }}
                  onPut={(chip, zone) => {
                    put(rule.id, chip, zone);
                  }}
                  onTake={(zone, index, label) => {
                    take(rule.id, zone, index, label);
                  }}
                  onFix={(fixed, label) => {
                    replace(rule.id, fixed, `${label}: done, in rule ${String(i + 1)}.`);
                  }}
                  onRemove={() => {
                    removeRule(rule.id);
                  }}
                />
              ))}
              <NewRuleZone picked={picked} dragging={dragging} onAdd={addRule} />
            </section>
          </div>

          <Outcome rules={rules} catalogue={catalogue} offered={offered} tools={tools} applied={applied} record={record} />
        </>
      )}
    </>
  );
}

interface ChipButtonProps {
  chip: Chip;
  picked: Chip | null;
  onPick: (chip: Chip) => void;
  onDrag: (chip: Chip | null) => void;
}

/** A chip of a tray: dragged into a rule, or pressed to be picked and then put where a rule offers. */
function ChipButton({ chip, picked, onPick, onDrag }: ChipButtonProps) {
  const face = chipFace(chip);
  const pressed = sameChip(picked, chip);
  const kind = chip.kind === 'person' ? chip.person.kind : chip.kind;
  return (
    // Not a <button>: some browsers do not drag one. It is a button to a screen reader and the keyboard all the same.
    <span
      role="button"
      tabIndex={0}
      className={`chip chip-${chip.kind}`}
      draggable
      aria-pressed={pressed}
      aria-label={`${face.label} (${kind})`}
      title={chip.kind === 'ability' ? abilityOf(chip.ability).actions.join(', ') : 'Drag into a rule, or press and then choose where it goes'}
      onClick={() => {
        onPick(chip);
      }}
      onKeyDown={(event) => {
        if (event.key === 'Enter' || event.key === ' ') {
          event.preventDefault();
          onPick(chip);
        }
      }}
      onDragStart={(event) => {
        event.dataTransfer.setData(CHIP_TYPE, JSON.stringify(chip));
        event.dataTransfer.setData('text/plain', face.label);
        event.dataTransfer.effectAllowed = 'copy';
        onDrag(chip);
      }}
      onDragEnd={() => {
        onDrag(null);
      }}
    >
      <i className={`bi ${pressed ? 'bi-check-lg' : face.icon}`} aria-hidden="true" /> {face.label}
    </span>
  );
}

function Tray({ title, children, error, loading = false }: { title: string; children: ReactNode; error?: unknown; loading?: boolean }) {
  const empty = Array.isArray(children) ? children.flat().length === 0 : children === null || children === undefined;
  const failed = error !== undefined && error !== null;
  return (
    <div className="tray">
      <h3>{title}</h3>
      {failed ? <p className="form-hint">{reasonOf(error, 'They could not be listed')}.</p> : null}
      {loading && empty && !failed ? <Loading /> : null}
      {!loading && empty && !failed ? <p className="form-hint">None.</p> : null}
      <div className="chips">{children}</div>
    </div>
  );
}

/** Adds a prefix of a bucket to the places of the tray. */
function PrefixForm({ buckets, onAdd }: { buckets: string[]; onAdd: (place: Place) => void }) {
  const [bucket, setBucket] = useState(buckets[0] ?? '');
  const [prefix, setPrefix] = useState('');
  const chosen = buckets.includes(bucket) ? bucket : (buckets[0] ?? '');
  const add = (event: FormEvent) => {
    event.preventDefault();
    if (prefix.trim() === '' || chosen === '') {
      return;
    }
    onAdd({ bucket: chosen, prefix: prefix.trim() });
    setPrefix('');
  };
  return (
    <form className="prefix-form" onSubmit={add} aria-label="Add a prefix of a bucket as a place">
      <select
        className="form-select form-select-sm"
        aria-label="Bucket of the prefix"
        value={chosen}
        onChange={(event) => {
          setBucket(event.target.value);
        }}
      >
        {buckets.map((name) => (
          <option key={name} value={name}>
            {name}
          </option>
        ))}
      </select>
      <input
        className="form-control form-control-sm"
        aria-label="Prefix"
        placeholder="photos/"
        spellCheck={false}
        autoCapitalize="none"
        value={prefix}
        onChange={(event) => {
          setPrefix(event.target.value);
        }}
      />
      <button type="submit" className="btn btn-outline-secondary btn-sm" title="Add this prefix as a place">
        <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Add</span>
      </button>
    </form>
  );
}

interface RuleCardProps {
  rule: Rule;
  number: number;
  offered: readonly Ability[];
  picked: Chip | null;
  dragging: Chip | null;
  removable: boolean;
  /** Whether its heading is to take the focus. */
  focus: boolean;
  onFocused: () => void;
  onPut: (chip: Chip, zone: Zone) => void;
  onTake: (zone: Zone, index: number, label: string) => void;
  onFix: (rule: Rule, label: string) => void;
  onRemove: () => void;
}

function RuleCard({ rule, number, offered, picked, dragging, removable, focus, onFocused, onPut, onTake, onFix, onRemove }: RuleCardProps) {
  const heading = `rule-${String(rule.id)}`;
  const advice = advise(rule, offered);
  const title = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    if (focus) {
      title.current?.focus();
      onFocused();
    }
  }, [focus, onFocused]);
  const chipsIn = (zone: Zone): Chip[] => {
    switch (zone) {
      case 'who':
        return rule.who.map((person: Person) => ({ kind: 'person', person }));
      case 'where':
        return rule.where.map((place) => ({ kind: 'place', place }));
      case 'may':
        return rule.may.map((ability) => ({ kind: 'ability', ability }));
      case 'never':
        return rule.never.map((ability) => ({ kind: 'ability', ability }));
    }
  };
  return (
    <article className="card card-body rule-card" aria-labelledby={heading}>
      <div className="rule-head">
        <h3 id={heading} ref={title} tabIndex={-1}>
          Rule {number}
        </h3>
        {removable ? (
          <button type="button" className="btn btn-outline-secondary btn-sm" onClick={onRemove} title="Remove this rule">
            <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Remove rule {number}</span>
          </button>
        ) : null}
      </div>
      <div className="rule-zones">
        {ZONES.map(({ zone, label, hint }) => (
          <DropZone
            key={zone}
            zone={zone}
            label={`${label} of rule ${String(number)}`}
            title={label}
            hint={hint}
            picked={picked}
            dragging={dragging}
            onPut={(chip) => {
              onPut(chip, zone);
            }}
          >
            {chipsIn(zone).map((chip, index) => {
              const face = chipFace(chip);
              return (
                <span key={JSON.stringify(chip)} className={`chip chip-${chip.kind} chip-placed${zone === 'never' ? ' chip-never' : ''}`}>
                  <i className={`bi ${face.icon}`} aria-hidden="true" /> {face.label}
                  <button
                    type="button"
                    className="chip-remove"
                    aria-label={`Take ${face.label} out of ${label} of rule ${String(number)}`}
                    title="Take it out"
                    onClick={() => {
                      onTake(zone, index, face.label);
                    }}
                  >
                    <i className="bi bi-x" aria-hidden="true" />
                  </button>
                </span>
              );
            })}
          </DropZone>
        ))}
      </div>
      <p className="rule-words">
        <i className="bi bi-chat-left-text" aria-hidden="true" /> {describeRule(rule)}
      </p>
      {advice.length === 0 ? null : (
        <ul className="advice" aria-label={`Advice on rule ${String(number)}`}>
          {advice.map((item, i) => (
            <AdviceItem key={`${String(i)} ${item.text}`} advice={item} onFix={onFix} />
          ))}
        </ul>
      )}
    </article>
  );
}

const ADVICE_ICON: Record<Advice['level'], string> = {
  missing: 'bi-exclamation-circle',
  warning: 'bi-exclamation-triangle',
  tip: 'bi-lightbulb',
};

function AdviceItem({ advice, onFix }: { advice: Advice; onFix: (rule: Rule, label: string) => void }) {
  return (
    <li className={`advice-${advice.level}`}>
      <i className={`bi ${ADVICE_ICON[advice.level]}`} aria-hidden="true" />
      <span>
        <span className="visually-hidden">{advice.level === 'missing' ? 'Missing: ' : advice.level === 'warning' ? 'Warning: ' : 'Tip: '}</span>
        {advice.text}
      </span>
      {advice.fix === undefined ? null : (
        <button
          type="button"
          className="btn btn-outline-primary btn-sm"
          onClick={() => {
            if (advice.fix !== undefined) {
              onFix(advice.fix.rule, advice.fix.label);
            }
          }}
        >
          {advice.fix.label}
        </button>
      )}
    </li>
  );
}

interface DropZoneProps {
  zone: Zone;
  /** What a screen reader calls it: "Who of rule 1". */
  label: string;
  title: string;
  hint: string;
  picked: Chip | null;
  dragging: Chip | null;
  onPut: (chip: Chip) => void;
  children: ReactNode;
}

function DropZone({ zone, label, title, hint, picked, dragging, onPut, children }: DropZoneProps) {
  const [over, setOver] = useState(false);
  const fitting = dragging !== null && fits(dragging, zone);
  const empty = Array.isArray(children) && children.length === 0;
  return (
    <div
      role="group"
      aria-label={label}
      className={`drop-zone drop-${zone}${fitting ? ' fits' : ''}${over && fitting ? ' over' : ''}`}
      onDragOver={(event) => {
        if (dragging === null || fits(dragging, zone)) {
          event.preventDefault();
          event.dataTransfer.dropEffect = 'copy';
          setOver(true);
        }
      }}
      onDragLeave={() => {
        setOver(false);
      }}
      onDrop={(event) => {
        event.preventDefault();
        setOver(false);
        const chip = chipOf(event) ?? dragging ?? undefined;
        if (chip !== undefined && fits(chip, zone)) {
          onPut(chip);
        }
      }}
    >
      <div className="drop-title">
        {title} <span className="form-hint">{hint}</span>
      </div>
      <div className="chips">
        {children}
        {empty ? <span className="drop-empty">Drop here</span> : null}
      </div>
      {picked !== null && fits(picked, zone) ? (
        <button
          type="button"
          className="btn btn-primary btn-sm put-here"
          onClick={() => {
            onPut(picked);
          }}
        >
          <i className="bi bi-box-arrow-in-down" aria-hidden="true" /> Put {chipFace(picked).label} in {label}
        </button>
      ) : null}
    </div>
  );
}

function NewRuleZone({ picked, dragging, onAdd }: { picked: Chip | null; dragging: Chip | null; onAdd: (chip?: Chip) => void }) {
  const [over, setOver] = useState(false);
  return (
    <div
      role="group"
      aria-label="A new rule"
      className={`drop-zone drop-new${dragging === null ? '' : ' fits'}${over ? ' over' : ''}`}
      onDragOver={(event) => {
        event.preventDefault();
        event.dataTransfer.dropEffect = 'copy';
        setOver(true);
      }}
      onDragLeave={() => {
        setOver(false);
      }}
      onDrop={(event) => {
        event.preventDefault();
        setOver(false);
        const chip = chipOf(event) ?? dragging ?? undefined;
        if (chip !== undefined) {
          onAdd(chip);
        }
      }}
    >
      <span className="drop-empty">Drop a chip here to start a new rule with it, or</span>{' '}
      <button
        type="button"
        className="btn btn-outline-secondary btn-sm"
        onClick={() => {
          onAdd(picked ?? undefined);
        }}
      >
        <i className="bi bi-plus-lg" aria-hidden="true" />{' '}
        {picked === null ? 'Add a rule' : `Start a new rule with ${chipFace(picked).label}`}
      </button>
    </div>
  );
}

interface IntentHelperProps {
  known: { users: readonly string[]; groups: readonly string[]; buckets: readonly string[] };
  offered: readonly Ability[];
  /** Makes a rule of what was read; gives its number. */
  onRule: (rule: Rule) => number;
}

/** "Say what you want": a sentence read into a rule, which is then shown to be changed. */
function IntentHelper({ known, offered, onRule }: IntentHelperProps) {
  const [sentence, setSentence] = useState('');
  const [answer, setAnswer] = useState<{ text: string; notOffered: string[] } | null>(null);
  const make = (event: FormEvent) => {
    event.preventDefault();
    if (sentence.trim() === '') {
      return;
    }
    const intent = readIntent(sentence, known, offered);
    if (intent.refused !== undefined) {
      setAnswer({ text: `No rule was made: ${intent.refused}`, notOffered: [] });
      return;
    }
    const nothing = intent.who.length === 0 && intent.may.length === 0 && intent.never.length === 0 && intent.where.length === 0;
    if (nothing) {
      setAnswer({ text: 'No rule was made: nothing in that names a user, group, bucket or ability the console knows.', notOffered: [] });
      return;
    }
    const number = onRule({ id: 0, who: intent.who, may: intent.may, never: intent.never, where: intent.where });
    setAnswer({
      text: `Made rule ${String(number)} from your words. Read it back below, and drag in anything it missed.`,
      notOffered: intent.notOffered,
    });
  };
  return (
    <section className="card card-body panel" aria-labelledby="composer-intent">
      <h2 id="composer-intent">Say what you want</h2>
      <form className="intent-form" onSubmit={make}>
        <label className="field field-full">
          <span>In your own words: who, what and where</span>
          <input
            className="form-control"
            name="intent"
            spellCheck={false}
            autoCapitalize="none"
            placeholder="auser can read, write and create sub-buckets but not delete in bucket1"
            value={sentence}
            onChange={(event) => {
              setSentence(event.target.value);
            }}
          />
        </label>
        <button type="submit" className="btn btn-primary" title="Make a rule of these words">
          <i className="bi bi-magic" aria-hidden="true" /> <span className="btn-text">Make a rule</span>
        </button>
      </form>
      <div role="status" aria-live="polite">
        {answer === null ? null : (
          <p className="form-hint">
            {answer.text}
            {answer.notOffered.length === 0 ? null : ` This node does not offer ${answer.notOffered.join(', ')}, so it was left out.`}
          </p>
        )}
      </div>
    </section>
  );
}

interface OutcomeProps {
  rules: Rule[];
  catalogue: PolicyCatalogue;
  offered: readonly Ability[];
  tools: PolicyTools;
  applied: Applied[];
  record: (name: string, change: (was: Applied | undefined) => Applied | undefined) => void;
}

/**
 * What the rules come to: one policy, and a role that gives it, for each set
 * of people. A policy applied earlier belongs to the first audience that
 * still has one of its rules; one that none has is listed, for it still
 * holds.
 */
function Outcome({ rules, catalogue, offered, tools, applied, record }: OutcomeProps) {
  const audiences = audiencesOf(rules);
  const claimed = new Map<string, Applied>();
  const taken = new Set<string>();
  for (const audience of audiences) {
    const ids = audience.rules.map((rule) => rule.id);
    const mine = applied.find((item) => !taken.has(item.name) && item.ruleIds.some((id) => ids.includes(id)));
    if (mine !== undefined) {
      claimed.set(audience.key, mine);
      taken.add(mine.name);
    }
  }
  // Whatever is left on the node of a policy no rule here has now: its policy, its role, whom it was given.
  const orphans = applied.filter((item) => !taken.has(item.name) && (item.given.length > 0 || item.policyMade || item.roleMade));
  const numberOf = (rule: Rule) => rules.findIndex((item) => item.id === rule.id) + 1;
  // A suggested name is no other audience's and no applied policy's: two sets of people never share one by chance.
  const suggestedFor = new Map<string, string>();
  const used = new Set(applied.map((item) => item.name));
  for (const audience of audiences) {
    const mine = claimed.get(audience.key);
    const name = mine?.name ?? uniqueName(suggestName(audience), used);
    used.add(name);
    suggestedFor.set(audience.key, name);
  }
  return (
    <section className="card card-body panel" aria-labelledby="composer-outcome">
      <h2 id="composer-outcome">What it comes to</h2>
      <p className="form-hint">
        A policy names no person, so the people of a rule are given its policy through a role made for it. Rules about
        the same people make one policy.
      </p>
      {audiences.length === 0 ? <p>Put someone in Who of a rule to see the policy it comes to.</p> : null}
      {audiences.map((audience) => {
        const mine = claimed.get(audience.key);
        return (
          <AudienceCard
            // A fresh card for other people; not when a policy is first applied, half way through applying it.
            key={audience.key}
            audience={audience}
            numberOf={numberOf}
            catalogue={catalogue}
            offered={offered}
            tools={tools}
            applied={mine}
            suggested={suggestedFor.get(audience.key) ?? suggestName(audience)}
            all={applied}
            claimedByOthers={new Set([...taken].filter((name) => name !== mine?.name))}
            record={record}
          />
        );
      })}
      {orphans.map((orphan) => (
        <OrphanCard key={orphan.name} orphan={orphan} record={record} />
      ))}
    </section>
  );
}

/** One step of applying a policy. */
interface Step {
  text: string;
  run: () => Promise<void>;
  /** What it has made true on the node once it is done, as the record of what was applied. */
  made?: (was: Applied) => Applied;
}

type StepState = 'waiting' | 'done' | 'failed';

/** A step that gives a person a role, keeping the roles they hold. */
function giveRole(person: Person, role: string): Step {
  if (person.kind === 'user') {
    return {
      text: `Give the user ${person.name} the role ${role}, keeping the roles they have`,
      run: () =>
        atVersion(
          () => unwrap(api.GET('/users/{name}', { params: { path: { name: person.name } } })),
          async (user) => {
            if (user.roles.includes(role)) {
              return;
            }
            await unwrap(
              api.PUT('/users/{name}', {
                params: { path: { name: person.name }, header: ifMatch(user.version) },
                body: { roles: [...user.roles, role], groups: user.groups, disabled: user.disabled },
              }),
            );
          },
        ),
    };
  }
  return {
    text: `Give the group ${person.name} the role ${role}, keeping the roles it has`,
    run: () =>
      atVersion(
        () => unwrap(api.GET('/groups/{name}', { params: { path: { name: person.name } } })),
        async (group) => {
          if (group.roles.includes(role)) {
            return;
          }
          await unwrap(
            api.PUT('/groups/{name}', {
              params: { path: { name: person.name }, header: ifMatch(group.version) },
              body: { roles: [...group.roles, role] },
            }),
          );
        },
      ),
  };
}

/** A step that takes a role from a person, keeping their other roles. */
function takeRole(person: Person, role: string): Step {
  if (person.kind === 'user') {
    return {
      text: `Take the role ${role} from the user ${person.name}, keeping their other roles`,
      run: () =>
        atVersion(
          () => unwrap(api.GET('/users/{name}', { params: { path: { name: person.name } } })),
          async (user) => {
            if (!user.roles.includes(role)) {
              return;
            }
            await unwrap(
              api.PUT('/users/{name}', {
                params: { path: { name: person.name }, header: ifMatch(user.version) },
                body: { roles: user.roles.filter((item) => item !== role), groups: user.groups, disabled: user.disabled },
              }),
            );
          },
        ),
    };
  }
  return {
    text: `Take the role ${role} from the group ${person.name}, keeping its other roles`,
    run: () =>
      atVersion(
        () => unwrap(api.GET('/groups/{name}', { params: { path: { name: person.name } } })),
        async (group) => {
          if (!group.roles.includes(role)) {
            return;
          }
          await unwrap(
            api.PUT('/groups/{name}', {
              params: { path: { name: person.name }, header: ifMatch(group.version) },
              body: { roles: group.roles.filter((item) => item !== role) },
            }),
          );
        },
      ),
  };
}

/** Runs steps in order, stopping at the first refusal; says how each went. */
async function runSteps(steps: Step[], onState: (states: StepState[]) => void, afterEach: (i: number) => void): Promise<void> {
  const states: StepState[] = steps.map(() => 'waiting');
  for (const [i, step] of steps.entries()) {
    try {
      await step.run();
    } catch (error) {
      states[i] = 'failed';
      onState([...states]);
      throw error;
    }
    states[i] = 'done';
    afterEach(i);
    onState([...states]);
  }
}

function without(people: readonly Person[], others: readonly Person[]): Person[] {
  return people.filter((person) => !others.some((other) => samePerson(person, other)));
}

interface PlanShown {
  steps: Step[];
  states: StepState[];
  text: string;
  name: string;
}

function PlanList({ plan }: { plan: PlanShown }) {
  return (
    <ol>
      {plan.steps.map((step, i) => (
        <li key={step.text} className={`step-${plan.states[i] ?? 'waiting'}`}>
          {step.text}
          {plan.states[i] === 'done' ? ' - done' : plan.states[i] === 'failed' ? ' - refused; nothing after it was done' : ''}
        </li>
      ))}
    </ol>
  );
}

interface AudienceCardProps {
  audience: Audience;
  numberOf: (rule: Rule) => number;
  catalogue: PolicyCatalogue;
  offered: readonly Ability[];
  tools: PolicyTools;
  /** What was applied before for these rules, if anything. */
  applied: Applied | undefined;
  /** The name it is offered: no other audience's, nor an applied policy's. */
  suggested: string;
  /** Everything applied in this visit: what was made under the name now chosen is gone on from. */
  all: Applied[];
  /** The names of policies other audiences on the screen have applied: never this card's to change. */
  claimedByOthers: ReadonlySet<string>;
  record: OutcomeProps['record'];
}

function AudienceCard({ audience, numberOf, catalogue, offered, tools, applied, suggested, all, claimedByOthers, record }: AudienceCardProps) {
  const [typed, setTyped] = useState<string | null>(null);
  // Once its role is made, the name is the policy's: a change of the rules changes that policy. Until
  // then another name may be chosen (a role of that name may be there already).
  const locked = applied?.roleMade === true;
  const name = locked ? applied.name : (typed ?? applied?.name ?? suggested);
  // What was applied under this name, which applying again goes on from.
  // Only this card's own, or one no rules on the screen have: another audience's policy is never changed from here.
  const othersName = claimedByOthers.has(name);
  const prior = othersName ? undefined : all.find((item) => item.name === name);
  const policy = composeDocument(audience.rules, catalogue, numberOf);
  const text = writePolicy(policy).text;
  const incomplete = audience.rules.filter((rule) => !complete(rule, offered));
  const ready = incomplete.length === 0 && validName(name) && !othersName && (policy.statements ?? []).length > 0;
  const validation = usePolicyValidation(text, { name }, ready);
  const refused = validation.state.status === 'checked' && !validation.state.result.valid;
  const action = useAction();
  const [shown, setPlan] = useState<PlanShown | null>(null);
  // A plan shown for a document or people that have changed since is shown no more, unless it has started.
  const plan = shown !== null && (shown.states.length > 0 || (shown.text === text && shown.name === name)) ? shown : null;
  const heading = `audience-${audienceKey(audience.who).replace(/[^A-Za-z0-9]/g, '-')}`;
  const people = listInWords(audience.who.map(personLabel));
  const ruleIds = audience.rules.map((rule) => rule.id);

  const stepsOf = (): Step[] => {
    const steps: Step[] = [];
    const sent = text;
    if (prior?.policyMade === true) {
      steps.push({
        text: `Change the policy ${name} to the document shown`,
        run: async () => {
          const typedDocument = typedPolicy('document', sent);
          await unwrap(
            api.PUT('/policies/{name}', {
              params: { path: { name } },
              body: { document: typedDocument.document },
              bodySerializer: () => typedDocument.body,
            }),
          );
        },
        made: (was) => ({ ...was, policyMade: true }),
      });
    } else {
      steps.push({
        text: `Create the policy ${name} with the document shown`,
        run: async () => {
          const typedDocument = typedPolicy('document', sent, { name });
          await unwrap(
            api.POST('/policies', { body: { name, document: typedDocument.document }, bodySerializer: () => typedDocument.body }),
          );
        },
        made: (was) => ({ ...was, policyMade: true }),
      });
    }
    if (prior?.roleMade !== true) {
      steps.push({
        text: `Create the role ${name}, which holds the policy ${name}`,
        run: async () => {
          await unwrap(api.POST('/roles', { body: { name, policies: [name] } }));
        },
        made: (was) => ({ ...was, roleMade: true }),
      });
    }
    for (const person of without(audience.who, prior?.given ?? [])) {
      steps.push({ ...giveRole(person, name), made: (was) => ({ ...was, given: [...without(was.given, [person]), person] }) });
    }
    for (const person of without(prior?.given ?? [], audience.who)) {
      steps.push({ ...takeRole(person, name), made: (was) => ({ ...was, given: without(was.given, [person]) }) });
    }
    return steps;
  };

  const apply = () => {
    if (plan === null) {
      return;
    }
    const { steps, text: sent, name: named } = plan;
    const snapshot = audience.rules;
    void action.run(async () => {
      await requireValidAtSave(tools, validation, sent, { name: named });
      await runSteps(
        steps,
        (states) => {
          setPlan({ ...plan, states });
        },
        (i) => {
          const made = steps[i]?.made;
          record(named, (was) => {
            const base = was ?? { name: named, ruleIds, policyMade: false, roleMade: false, given: [] };
            return made === undefined ? base : made(base);
          });
        },
      );
      record(named, (was) => ({
        ...(was ?? { name: named, policyMade: true, roleMade: true, given: [] }),
        ruleIds,
        given: audience.who,
        text: sent,
        rules: snapshot,
      }));
      if (applied !== undefined && applied.name !== named) {
        // What was made earlier under another name is these rules' no more: it is listed as left on the node.
        const left = applied.name;
        record(left, (was) => (was === undefined ? was : { ...was, ruleIds: [] }));
      }
    });
  };

  const done = prior !== undefined && prior.text !== undefined ? prior : undefined;
  const changedSince =
    prior !== undefined &&
    (prior.text !== text || without(audience.who, prior.given).length > 0 || without(prior.given, audience.who).length > 0);

  return (
    <article className="audience" aria-labelledby={heading}>
      <h3 id={heading}>
        For {people} <span className="form-hint">(rule {audience.rules.map(numberOf).join(', ')})</span>
      </h3>
      <label className="field">
        <span>Name of the policy and of its role</span>
        <input
          className="form-control"
          name="policy-name"
          spellCheck={false}
          autoCapitalize="none"
          value={name}
          readOnly={locked}
          aria-invalid={!validName(name)}
          onChange={(event) => {
            setTyped(event.target.value);
          }}
        />
      </label>
      {prior === undefined ? null : (
        <p className="form-hint">
          Applied before as {prior.name}
          {prior.given.length === 0 ? '' : `, given to ${listInWords(prior.given.map(personLabel))}`}: applying again
          changes that policy, gives its role to anyone new and takes it from anyone no longer in Who.
        </p>
      )}
      {applied !== undefined && applied.name !== name ? (
        <p className="form-hint">
          The policy {applied.name} made earlier for these rules is left on the node under that name: delete it on the
          Policies screen if it is not wanted.
        </p>
      ) : null}
      {othersName ? (
        <p className="form-hint text-danger">
          {name} is the policy of other rules on this screen. Choose another name.
        </p>
      ) : null}
      {validName(name) ? null : (
        <p className="form-hint text-danger">
          A name is 1 to 64 letters, digits and + = , . @ _ -, and starts with a letter or a digit.
        </p>
      )}
      {incomplete.length === 0 ? null : (
        <p className="form-hint">
          Rule {incomplete.map(numberOf).join(', ')} is missing something - see its advice. It is applied once it is
          complete.
        </p>
      )}
      <details className="policy-preview" open>
        <summary>The policy as it will be sent</summary>
        <pre aria-label={`Policy for ${people} as JSON`}>{text}</pre>
      </details>
      <ValidationLine state={validation.state} ready={ready} />
      <ProblemNotice error={action.error} />
      {plan === null ? (
        <div className="d-flex flex-wrap gap-2">
          <button
            type="button"
            className="btn btn-primary"
            disabled={!ready || refused || action.busy}
            onClick={() => {
              setPlan({ steps: stepsOf(), states: [], text, name });
            }}
          >
            <i className="bi bi-check2-square" aria-hidden="true" /> {prior === undefined ? 'Apply…' : 'Apply again…'}
          </button>
        </div>
      ) : (
        <div className="apply-plan">
          <p>{plan.states.length === 0 ? 'Applying this will:' : 'Applying:'}</p>
          <PlanList plan={plan} />
          {plan.states.length === 0 ? (
            <div className="d-flex flex-wrap gap-2">
              <button type="button" className="btn btn-primary" disabled={action.busy} onClick={apply}>
                <i className="bi bi-check-lg" aria-hidden="true" /> Apply now
              </button>
              <button
                type="button"
                className="btn btn-outline-secondary"
                onClick={() => {
                  setPlan(null);
                }}
              >
                Cancel
              </button>
            </div>
          ) : (
            <button
              type="button"
              className="btn btn-outline-secondary btn-sm"
              disabled={action.busy}
              onClick={() => {
                setPlan(null);
              }}
            >
              Close
            </button>
          )}
        </div>
      )}
      <p role="status" className="form-hint">
        {done === undefined ? '' : `Applied as the policy and role ${done.name}.`}
        {done !== undefined && changedSince ? ' The rules have changed since: apply again to send the change.' : ''}
      </p>
      {done === undefined ? null : <CheckIt key={done.text} rules={done.rules ?? []} catalogue={catalogue} />}
    </article>
  );
}

/** A policy applied earlier whose rules are no longer on the screen: it still holds, and can be taken away. */
function OrphanCard({ orphan, record }: { orphan: Applied; record: OutcomeProps['record'] }) {
  const action = useAction();
  const [plan, setPlan] = useState<PlanShown | null>(null);
  const steps = (): Step[] =>
    orphan.given.map((person) => ({ ...takeRole(person, orphan.name), made: (was: Applied) => ({ ...was, given: without(was.given, [person]) }) }));
  const run = () => {
    if (plan === null) {
      return;
    }
    const { steps: planned } = plan;
    void action.run(async () => {
      await runSteps(
        planned,
        (states) => {
          setPlan({ ...plan, states });
        },
        (i) => {
          const made = planned[i]?.made;
          record(orphan.name, (was) => (was === undefined || made === undefined ? was : made(was)));
        },
      );
    });
  };
  return (
    <article className="audience" aria-label={`Applied earlier: ${orphan.name}`}>
      <p>
        <i className="bi bi-exclamation-triangle" aria-hidden="true" /> The policy {orphan.name}, applied earlier, is in
        no rule here now
        {orphan.given.length > 0
          ? `, and still holds for ${listInWords(orphan.given.map(personLabel))}.`
          : ' and is given to nobody by the composer.'}{' '}
        Left on the node: {listInWords([...(orphan.policyMade ? [`the policy ${orphan.name}`] : []), ...(orphan.roleMade ? [`the role ${orphan.name}`] : [])]) || 'nothing it made'}
        ; delete what is not wanted on the Policies and Roles screens.
      </p>
      <ProblemNotice error={action.error} />
      {orphan.given.length === 0 && plan === null ? null : plan === null ? (
        <button
          type="button"
          className="btn btn-outline-danger btn-sm"
          onClick={() => {
            setPlan({ steps: steps(), states: [], text: '', name: orphan.name });
          }}
        >
          Take it away…
        </button>
      ) : (
        <div className="apply-plan">
          <PlanList plan={plan} />
          {plan.states.length === 0 ? (
            <div className="d-flex flex-wrap gap-2">
              <button type="button" className="btn btn-danger btn-sm" disabled={action.busy} onClick={run}>
                Take it away now
              </button>
              <button
                type="button"
                className="btn btn-outline-secondary btn-sm"
                onClick={() => {
                  setPlan(null);
                }}
              >
                Cancel
              </button>
            </div>
          ) : null}
        </div>
      )}
    </article>
  );
}

function ValidationLine({ state, ready }: { state: ReturnType<typeof usePolicyValidation>['state']; ready: boolean }) {
  let line: ReactNode = null;
  if (!ready) {
    line = 'The node checks the policy once every rule of it is complete.';
  } else if (state.status === 'checking') {
    line = 'The node is checking the policy…';
  } else if (state.status === 'checked' && state.result.valid) {
    line = (
      <>
        <i className="bi bi-check-circle text-success" aria-hidden="true" /> The node finds no fault in the policy.
      </>
    );
  } else if (state.status === 'checked') {
    line = (
      <>
        The node finds faults in the policy, so it cannot be applied:
        <ul>
          {state.result.faults.map((fault) => (
            <li key={`${fault.pointer} ${fault.reason}`}>
              {fault.pointer === '' ? '' : <code>{fault.pointer}</code>} {fault.reason}
            </li>
          ))}
        </ul>
      </>
    );
  } else if (state.status === 'failed') {
    line = `The node could not check the policy: ${reasonOf(state.error, 'the request failed')}.`;
  } else if (state.status === 'absent') {
    line = 'This node does not check policies as they are written; it checks the policy when it is applied.';
  }
  return (
    <div className="form-hint validation-line" role="status" aria-live="polite">
      {line}
    </div>
  );
}

/** One answer of "Check it". */
interface Checked {
  probe: Probe;
  answer?: AccessExplanation;
  error?: unknown;
}

/** The words of the node's answer: what decided, as it says it - the console reckons nothing. */
function decidedBy(answer: AccessExplanation): string {
  if (!answer.authenticates) {
    return answer.not_authenticated === 'user_disabled' ? 'the user is disabled and would not sign in' : 'they would not sign in';
  }
  const effect = answer.allowed === true ? 'Allow' : 'Deny';
  const cited = (answer.statements ?? []).find((statement) => statement.effect === effect);
  if (cited !== undefined) {
    return cited.readable
      ? `${cited.effect} of ${cited.policy ?? cited.source}${cited.sid === undefined ? '' : ` (${cited.sid})`}`
      : `a ${cited.effect} of a policy you may not read`;
  }
  if (answer.source === 'rule') {
    return `the rule ${answer.rule ?? ''}`;
  }
  if (answer.source === 'none') {
    return 'no statement allows it';
  }
  return `the ${answer.source ?? 'node'}`;
}

/** Asks the node what it decides for each person, place and ability of the applied rules. */
function CheckIt({ rules, catalogue }: { rules: Rule[]; catalogue: PolicyCatalogue }) {
  const all = useMemo(() => probesOf(rules, catalogue), [rules, catalogue]);
  const probes = all.slice(0, MOST_PROBES);
  const [results, setResults] = useState<Checked[] | null>(null);
  const [busy, setBusy] = useState(false);
  const stop = useRef<AbortController | null>(null);
  useEffect(
    () => () => {
      stop.current?.abort();
    },
    [],
  );
  const groupsOnly = all.length === 0;

  const check = () => {
    stop.current?.abort();
    const controller = new AbortController();
    stop.current = controller;
    setBusy(true);
    setResults([]);
    void (async () => {
      const done: Checked[] = [];
      for (const probe of probes) {
        try {
          const answer = await unwrap(
            api.GET('/access/explain', {
              params: { query: { user: probe.user, action: probe.action, bucket: probe.bucket, key: probe.key } },
              signal: controller.signal,
            }),
          );
          done.push({ probe, answer });
        } catch (error) {
          if (controller.signal.aborted) {
            return;
          }
          done.push({ probe, error });
        }
        setResults([...done]);
      }
      setBusy(false);
    })();
  };

  const answered = (results ?? []).filter((item) => item.answer !== undefined);
  const asMeant = answered.filter((item) => (item.answer?.allowed === true ? 'allowed' : 'refused') === item.probe.expected);
  const finished = results !== null && !busy;

  return (
    <div className="check-it">
      <button type="button" className="btn btn-outline-primary" disabled={busy || groupsOnly} onClick={check}>
        <i className="bi bi-person-check" aria-hidden="true" /> {busy ? 'Checking…' : 'Check it'}
      </button>{' '}
      <span className="form-hint">
        {groupsOnly
          ? 'The node is asked about users; a group is checked by asking about one of its users on the Who may do this? screen.'
          : `Asks the node what it decides for each user, place and action - of an object such as ${sampleKey(rules[0]?.where[0] ?? { bucket: '', prefix: '' })}.`}
        {all.length > MOST_PROBES ? ` Only the first ${String(MOST_PROBES)} of ${String(all.length)} questions are asked.` : ''}
      </span>
      <p role="status" className={finished ? (asMeant.length === probes.length ? 'text-success' : 'text-danger') : ''}>
        {!finished
          ? ''
          : asMeant.length === probes.length
            ? `All ${String(probes.length)} answers of the node are as the rules meant.`
            : `${String(probes.length - asMeant.length)} of ${String(probes.length)} answers are not as the rules meant: another policy of theirs may allow or refuse it, or a question was refused.`}
      </p>
      {results === null || results.length === 0 ? null : (
        <table className="table table-sm align-middle grid check-table">
          <thead>
            <tr>
              <th scope="col">User</th>
              <th scope="col">Ability</th>
              <th scope="col">Action</th>
              <th scope="col">Where</th>
              <th scope="col">Meant</th>
              <th scope="col">The node says</th>
            </tr>
          </thead>
          <tbody>
            {results.map(({ probe, answer, error }, i) => {
              const said = answer === undefined ? undefined : answer.allowed === true ? 'allowed' : 'refused';
              const ok = said === probe.expected;
              return (
                <tr key={`${String(i)} ${probe.user} ${probe.action} ${placeLabel(probe.place)}`} className={ok ? '' : 'check-differs'}>
                  <td data-label="User">{probe.user}</td>
                  <td data-label="Ability">{abilityOf(probe.ability).label}</td>
                  <td data-label="Action">
                    <code>{probe.action}</code>
                  </td>
                  <td data-label="Where">{placeLabel(probe.place)}</td>
                  <td data-label="Meant">{probe.expected === 'allowed' ? 'Allowed' : 'Refused'}</td>
                  <td data-label="The node says">
                    {answer === undefined ? (
                      <>Not answered: {reasonOf(error, 'the request failed')}</>
                    ) : (
                      <>
                        <i className={`bi ${ok ? 'bi-check-circle text-success' : 'bi-x-circle text-danger'}`} aria-hidden="true" />{' '}
                        {said === 'allowed' ? 'Allowed' : 'Refused'} - {decidedBy(answer)}
                        {ok ? '' : ' (not as meant)'}
                      </>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </div>
  );
}
