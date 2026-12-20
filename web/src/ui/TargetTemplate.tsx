import { useId, useLayoutEffect, useRef, useState } from 'react';

import { MOST_NUMBER_WIDTH, MOST_SUB_PARTS } from './transforms';

/** The largest a template may be, as the contract says (`TransformTarget.template`). */
const MOST_TEMPLATE_LENGTH = 1024;

/** The width a padded number is offered with first: `{n:4}` is 0001. */
const DEFAULT_NUMBER_WIDTH = '4';

/** What is said of a width of a padded number that is not one. */
export const NUMBER_WIDTH_RULE = `A padded number has 1 to ${String(MOST_NUMBER_WIDTH)} digits: {n:4} is 0001 for the first copy.`;

/** A template that numbers the copies of each item: the example the field shows. */
export const TEMPLATE_EXAMPLE = '{sub1}/{item}/{item}_{n:4}.{ext}';

/** What each placeholder stands for, as its chip's hint says. */
const MEANINGS: Record<string, string> = {
  '{item}': 'the item',
  '{seq}': 'the sequence part of the name',
  '{n}': "the copy's number among the copies of its item, from 1",
  '{uuid}': 'a UUID of its own for each copy',
  '.{ext}': 'the extension with its dot, left out when the name has none',
  '/': 'a step into a sub-bucket, made when missing',
};

/** What a chip stands for, in words. */
function meaningOf(placeholder: string): string {
  const sub = /^\{sub(\d)\}$/.exec(placeholder);
  if (sub !== null) {
    return `the sub-bucket part ${sub[1] ?? ''} of the name`;
  }
  return Object.hasOwn(MEANINGS, placeholder) ? (MEANINGS[placeholder] ?? placeholder) : placeholder;
}

/** A padded number as typed, `{n:W}`, or undefined when W is not a whole number from 1 to 9. */
export function paddedNumberOf(width: string): string | undefined {
  const trimmed = width.trim();
  return /^[1-9]$/.test(trimmed) && Number(trimmed) <= MOST_NUMBER_WIDTH ? `{n:${trimmed}}` : undefined;
}

interface TargetTemplateProps {
  value: string;
  /** How many sub-bucket parts the name has: a chip each, `{sub1}` first. */
  subs: number;
  disabled: boolean;
  onChange: (value: string) => void;
}

/**
 * Where below the target a copy goes and what it is called (ADR-0049): a
 * field, with chips that put a placeholder where the cursor is - `{item}`,
 * `{seq}`, `{sub1}`.., `{n}`, `{uuid}`, `.{ext}` - and a padded number
 * `{n:W}` of the width chosen. Empty is the layout of a rule without one.
 * The API judges the template when the rule is tried or saved.
 */
export function TargetTemplate({ value, subs, disabled, onChange }: TargetTemplateProps) {
  const hintId = useId();
  const widthHintId = useId();
  const inputRef = useRef<HTMLInputElement>(null);
  const [width, setWidth] = useState(DEFAULT_NUMBER_WIDTH);
  // Where the cursor goes once a chip's placeholder is in the field: after it.
  const caretRef = useRef<number | null>(null);
  useLayoutEffect(() => {
    const caret = caretRef.current;
    if (caret !== null && inputRef.current !== null) {
      caretRef.current = null;
      inputRef.current.focus();
      inputRef.current.setSelectionRange(caret, caret);
    }
  });
  const padded = paddedNumberOf(width);
  const insert = (text: string) => {
    const input = inputRef.current;
    const start = input?.selectionStart ?? value.length;
    const end = input?.selectionEnd ?? value.length;
    const next = (value.slice(0, start) + text + value.slice(end)).slice(0, MOST_TEMPLATE_LENGTH);
    onChange(next);
    caretRef.current = Math.min(start + text.length, next.length);
  };
  const chips = [
    '{item}',
    '{seq}',
    ...Array.from({ length: Math.min(subs, MOST_SUB_PARTS) }, (_, index) => `{sub${String(index + 1)}}`),
    '{n}',
    '{uuid}',
    '.{ext}',
    '/',
  ];
  return (
    <div className="target-template">
      <label className="field field-full">
        <span>Target template (optional)</span>
        <input
          ref={inputRef}
          className="form-control font-monospace"
          name="target_template"
          maxLength={MOST_TEMPLATE_LENGTH}
          placeholder={TEMPLATE_EXAMPLE}
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          aria-describedby={hintId}
          disabled={disabled}
          value={value}
          onChange={(event) => {
            onChange(event.target.value);
          }}
        />
      </label>
      <div className="chips template-chips" role="group" aria-label="Placeholders">
        {chips.map((chip) => (
          <button
            key={chip}
            type="button"
            className="chip chip-insert font-monospace"
            title={`Put ${chip} where the cursor is: ${meaningOf(chip)}`}
            aria-label={`Insert ${chip}`}
            disabled={disabled}
            onClick={() => {
              insert(chip);
            }}
          >
            {chip}
          </button>
        ))}
      </div>
      <div className="template-number d-flex flex-wrap align-items-end gap-2">
        <label className="field">
          <span>Digits of a padded number</span>
          <input
            className="form-control"
            name="number_width"
            inputMode="numeric"
            autoComplete="off"
            maxLength={1}
            aria-describedby={widthHintId}
            aria-invalid={padded === undefined ? true : undefined}
            disabled={disabled}
            value={width}
            onChange={(event) => {
              setWidth(event.target.value);
            }}
          />
        </label>
        <button
          type="button"
          className="chip chip-insert font-monospace"
          title={
            padded === undefined
              ? `A padded number has 1 to ${String(MOST_NUMBER_WIDTH)} digits`
              : `Put ${padded} where the cursor is: the copy's number with zeros in front, ${'1'.padStart(Number(width.trim()), '0')} for the first`
          }
          aria-label={padded === undefined ? 'Insert a padded number' : `Insert ${padded}`}
          disabled={disabled || padded === undefined}
          onClick={() => {
            if (padded !== undefined) {
              insert(padded);
            }
          }}
        >
          {padded ?? '{n:?}'}
        </button>
      </div>
      <p id={widthHintId} className="form-hint template-width-fault">
        {padded === undefined ? NUMBER_WIDTH_RULE : ''}
      </p>
      <p id={hintId} className="form-hint">
        Empty: the copies go to the item&apos;s sub-bucket with a UUID for a name, as without a template. With one, each
        step before a / is a sub-bucket, made when missing; the last step is the file name, which holds {'{uuid}'}, or{' '}
        {'{n}'} with {'{item}'} in the template, so that no two copies share a name. Not with sub-buckets around the
        item.
      </p>
    </div>
  );
}
