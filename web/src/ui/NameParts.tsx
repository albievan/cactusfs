import { useId, useLayoutEffect, useRef } from 'react';

import type { NamePart } from '../api/client';
import { MOST_LITERAL_LENGTH, MOST_NAME_PARTS, MOST_PART_LENGTH } from './transforms';

/** What a part is used as (`NamePart.role`). */
export type PartRole = NamePart['role'];

/** What a part is made of (`NamePart.class`). */
export type PartClass = NonNullable<NamePart['class']>;

/** One part of a name as it is typed in the form: its length as its text. */
export interface PartDraft {
  /** Which row it is, kept while rows move, for React and for the keyboard. */
  key: number;
  role: PartRole;
  /** A fixed number of characters, or the rest of the stem. */
  sizing: 'fixed' | 'rest';
  /** The number of characters as typed, for a fixed part. */
  length: string;
  class: PartClass;
  /** The fixed text of a literal. */
  text: string;
}

/** What is said of a part whose number of characters is not one. */
export const PART_LENGTH_RULE = `A part has a whole number of characters from 1 to ${String(MOST_PART_LENGTH)}, or takes the rest of the name.`;

/** The words of each role, as the form offers them. */
const ROLES: readonly (readonly [PartRole, string])[] = [
  ['item', 'The item'],
  ['sub', 'A sub-bucket'],
  ['seq', 'The sequence'],
  ['ignore', 'Ignored'],
  ['literal', 'Text'],
];

/** The words of each class, as the form offers them. */
const CLASSES: readonly (readonly [PartClass, string])[] = [
  ['digits', 'Digits'],
  ['alnum', 'Letters and digits'],
  ['any', 'Any character'],
];

/** The rows of the form for parts of a rule: keyed from 1. */
export function partDraftsOf(parts: readonly NamePart[]): PartDraft[] {
  return parts.map((part, index) => ({
    key: index + 1,
    role: part.role,
    sizing: part.rest === true ? 'rest' : 'fixed',
    length: part.rest === true || part.role === 'literal' ? '' : String(part.length ?? 0),
    class: part.class ?? 'digits',
    text: part.text ?? '',
  }));
}

/** A key no row of `parts` has. */
export function nextPartKey(parts: readonly PartDraft[]): number {
  return parts.reduce((most, part) => Math.max(most, part.key), 0) + 1;
}

/** The number of characters of a fixed part as typed, or undefined when it is not a whole number within bounds. */
export function partLengthOf(text: string): number | undefined {
  const trimmed = text.trim();
  if (!/^\d{1,3}$/.test(trimmed)) {
    return undefined;
  }
  const value = Number(trimmed);
  return value >= 1 && value <= MOST_PART_LENGTH ? value : undefined;
}

/**
 * The parts as the contract has them, or undefined while the length of a
 * fixed part is not a number: a literal has its text and no class; a part
 * of the rest has `rest` and no length. Whether they can be kept is the
 * API's to judge.
 */
export function namePartsOf(parts: readonly PartDraft[]): NamePart[] | undefined {
  const out: NamePart[] = [];
  for (const part of parts) {
    if (part.role === 'literal') {
      out.push({ role: 'literal', text: part.text });
      continue;
    }
    if (part.sizing === 'rest') {
      out.push({ rest: true, class: part.class, role: part.role });
      continue;
    }
    const length = partLengthOf(part.length);
    if (length === undefined) {
      return undefined;
    }
    out.push({ length, class: part.class, role: part.role });
  }
  return out;
}

/**
 * Where a row is in the name, in words: "the first 6 characters", "the
 * last 3 characters", "characters 7 to 9", "the rest". Rows before the rest
 * count from the start, rows after it from the end. It says what the rows
 * say and decides nothing.
 */
export function placeOfPart(parts: readonly PartDraft[], index: number): string {
  const sizeOf = (part: PartDraft): number | undefined =>
    part.role === 'literal' ? part.text.length : part.sizing === 'rest' ? undefined : partLengthOf(part.length);
  const part = parts[index];
  if (part === undefined) {
    return '';
  }
  if (part.role !== 'literal' && part.sizing === 'rest') {
    return 'the rest';
  }
  const size = sizeOf(part);
  if (size === undefined || size === 0) {
    return '';
  }
  const unit = size === 1 ? 'character' : 'characters';
  const rest = parts.findIndex((one) => one.role !== 'literal' && one.sizing === 'rest');
  if (rest >= 0 && index > rest) {
    let after = 0;
    for (const one of parts.slice(index + 1)) {
      const n = sizeOf(one);
      if (n === undefined) {
        return '';
      }
      after += n;
    }
    return after === 0
      ? `the last ${size === 1 ? 'character' : `${String(size)} characters`}`
      : `${String(size)} ${unit}, ${String(after)} before the end`;
  }
  let before = 0;
  for (const one of parts.slice(0, index)) {
    const n = sizeOf(one);
    if (n === undefined) {
      return '';
    }
    before += n;
  }
  return before === 0
    ? `the first ${size === 1 ? 'character' : `${String(size)} characters`}`
    : `characters ${String(before + 1)} to ${String(before + size)}`;
}

interface NamePartsProps {
  parts: readonly PartDraft[];
  disabled: boolean;
  onChange: (parts: PartDraft[]) => void;
}

/**
 * The parts of a file name's stem, a row each, in their order (ADR-0049):
 * how long each is - a fixed number of characters or the rest - what it is
 * made of and what it is used as: the item, a sub-bucket, the sequence,
 * ignored, or fixed text. Rows are added, moved and removed; the API judges
 * what they say when the rule is tried or saved.
 */
export function NameParts({ parts, disabled, onChange }: NamePartsProps) {
  const hintId = useId();
  const listRef = useRef<HTMLOListElement>(null);
  const addRef = useRef<HTMLButtonElement>(null);
  // Where the keyboard goes once the rows are shown again after a move or a
  // removal: a control of a row by its key, or "Add a part" (key null).
  const focusRef = useRef<{ key: number | null; actions: readonly string[] } | null>(null);
  useLayoutEffect(() => {
    const wanted = focusRef.current;
    if (wanted === null) {
      return;
    }
    focusRef.current = null;
    if (wanted.key === null) {
      addRef.current?.focus();
      return;
    }
    const row = listRef.current?.querySelector(`li[data-part="${String(wanted.key)}"]`);
    for (const action of wanted.actions) {
      const control = row?.querySelector<HTMLElement>(`[data-action="${action}"]`);
      if (control !== null && control !== undefined && !control.hasAttribute('disabled')) {
        control.focus();
        return;
      }
    }
  });
  const set = (key: number, change: Partial<PartDraft>) => {
    onChange(parts.map((part) => (part.key === key ? { ...part, ...change } : part)));
  };
  const move = (index: number, by: number) => {
    const next = [...parts];
    const [moved] = next.splice(index, 1);
    if (moved !== undefined) {
      next.splice(index + by, 0, moved);
      // The same action on the moved row, or the other one where it is at an end.
      focusRef.current = { key: moved.key, actions: by < 0 ? ['up', 'down'] : ['down', 'up'] };
      onChange(next);
    }
  };
  const remove = (index: number) => {
    const next = parts.filter((_, at) => at !== index);
    // The next row's "Use as", or "Add a part" after the last row.
    const after = parts[index + 1];
    focusRef.current = after === undefined ? { key: null, actions: [] } : { key: after.key, actions: ['role'] };
    onChange(next);
  };
  return (
    <div className="name-parts">
      <ol ref={listRef} className="name-parts-list" aria-label="Name parts">
        {parts.map((part, index) => {
          const n = String(index + 1);
          const place = placeOfPart(parts, index);
          const literal = part.role === 'literal';
          const lengthHintId = `${hintId}-length-${String(part.key)}`;
          const lengthWrong = partLengthOf(part.length) === undefined;
          return (
            <li key={part.key} className="name-part" data-part={part.key}>
              <fieldset className="name-part-fields">
                <legend className="name-part-legend">
                  Part {n}
                  {place === '' ? null : <span className="form-hint"> - {place}</span>}
                </legend>
                <label className="field">
                  <span>Use as</span>
                  <select
                    className="form-select"
                    aria-label={`Part ${n}: use as`}
                    data-action="role"
                    disabled={disabled}
                    value={part.role}
                    onChange={(event) => {
                      const role = ROLES.find(([value]) => value === event.target.value)?.[0] ?? 'ignore';
                      set(part.key, { role });
                    }}
                  >
                    {ROLES.map(([value, words]) => (
                      <option key={value} value={value}>
                        {words}
                      </option>
                    ))}
                  </select>
                </label>
                {literal ? (
                  <label className="field">
                    <span>Text</span>
                    <input
                      className="form-control"
                      aria-label={`Part ${n}: text`}
                      maxLength={MOST_LITERAL_LENGTH}
                      autoCapitalize="none"
                      autoComplete="off"
                      spellCheck={false}
                      aria-describedby={hintId}
                      disabled={disabled}
                      value={part.text}
                      onChange={(event) => {
                        set(part.key, { text: event.target.value });
                      }}
                    />
                  </label>
                ) : (
                  <>
                    <label className="field">
                      <span>Length</span>
                      <select
                        className="form-select"
                        aria-label={`Part ${n}: length`}
                        disabled={disabled}
                        value={part.sizing}
                        onChange={(event) => {
                          set(part.key, {
                            sizing: event.target.value === 'rest' ? 'rest' : 'fixed',
                            length: part.length === '' ? '1' : part.length,
                          });
                        }}
                      >
                        <option value="fixed">A fixed number of characters</option>
                        <option value="rest">The rest of the name</option>
                      </select>
                    </label>
                    {part.sizing === 'fixed' ? (
                      <label className="field">
                        <span>Characters</span>
                        <input
                          className="form-control"
                          aria-label={`Part ${n}: characters`}
                          inputMode="numeric"
                          autoComplete="off"
                          aria-describedby={`${lengthHintId} ${hintId}`}
                          aria-invalid={lengthWrong ? true : undefined}
                          disabled={disabled}
                          value={part.length}
                          onChange={(event) => {
                            set(part.key, { length: event.target.value });
                          }}
                        />
                        <span id={lengthHintId} className="form-hint name-part-fault">
                          {lengthWrong ? PART_LENGTH_RULE : ''}
                        </span>
                      </label>
                    ) : null}
                    <label className="field">
                      <span>Made of</span>
                      <select
                        className="form-select"
                        aria-label={`Part ${n}: made of`}
                        disabled={disabled}
                        value={part.class}
                        onChange={(event) => {
                          const value = CLASSES.find(([one]) => one === event.target.value)?.[0] ?? 'digits';
                          set(part.key, { class: value });
                        }}
                      >
                        {CLASSES.map(([value, words]) => (
                          <option key={value} value={value}>
                            {words}
                          </option>
                        ))}
                      </select>
                    </label>
                  </>
                )}
                <div className="name-part-actions d-flex flex-wrap gap-1">
                  <button
                    type="button"
                    className="btn btn-outline-secondary btn-sm"
                    aria-label={`Move part ${n} up`}
                    title={`Move part ${n} before the part above it`}
                    data-action="up"
                    disabled={disabled || index === 0}
                    onClick={() => {
                      move(index, -1);
                    }}
                  >
                    <i className="bi bi-arrow-up" aria-hidden="true" />
                  </button>
                  <button
                    type="button"
                    className="btn btn-outline-secondary btn-sm"
                    aria-label={`Move part ${n} down`}
                    title={`Move part ${n} after the part below it`}
                    data-action="down"
                    disabled={disabled || index === parts.length - 1}
                    onClick={() => {
                      move(index, 1);
                    }}
                  >
                    <i className="bi bi-arrow-down" aria-hidden="true" />
                  </button>
                  <button
                    type="button"
                    className="btn btn-outline-danger btn-sm"
                    aria-label={`Remove part ${n}`}
                    title={parts.length === 1 ? 'A name has at least one part' : `Remove part ${n} from the name`}
                    disabled={disabled || parts.length === 1}
                    onClick={() => {
                      remove(index);
                    }}
                  >
                    <i className="bi bi-trash" aria-hidden="true" />
                  </button>
                </div>
              </fieldset>
            </li>
          );
        })}
      </ol>
      <p id={hintId} className="form-hint">
        The parts are read in order from the start of the file name, before its extension. A fixed part before the
        rest counts from the start, one after it from the end: &quot;the last 3 characters&quot; is a part of 3 after
        the rest. At most {MOST_NAME_PARTS} parts, one of them the rest; text is at most {MOST_LITERAL_LENGTH} letters,
        digits, _ or -.
      </p>
      <button
        ref={addRef}
        type="button"
        className="btn btn-outline-secondary btn-sm"
        title="Add a part at the end of the name"
        disabled={disabled || parts.length >= MOST_NAME_PARTS}
        onClick={() => {
          onChange([
            ...parts,
            { key: nextPartKey(parts), role: 'ignore', sizing: 'fixed', length: '1', class: 'any', text: '' },
          ]);
        }}
      >
        <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Add a part</span>
      </button>
    </div>
  );
}
