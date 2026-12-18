import { exactBytesHint, notASize, SIZE_UNITS, type SizeText, type SizeUnit } from './size';

export type { SizeText } from './size';

/** A stored size a field began from: the amount it was shown as, and the bytes it is. */
export interface StoredSize {
  initial: SizeText;
  bytes: number;
}

/** Whether a field is as it began from a stored size. */
function unchanged(value: SizeText, stored: StoredSize | undefined): boolean {
  return stored !== undefined && value.text === stored.initial.text && value.unit === stored.initial.unit;
}

/**
 * The exact bytes a size field stands for, for the hint under it (PLAN
 * AM.7): "= 1,048,576 bytes", nothing while the field is empty, the rule
 * when the amount is not a size, and - while the field is as it began from
 * a stored size no amount shows exactly - that size, marked as shown rounded.
 */
export function exactHint(value: SizeText, stored?: StoredSize): string {
  return exactBytesHint(value, stored);
}

/**
 * The hint of exactHint, said to a screen reader when it changes. Nothing
 * while there is nothing to say.
 */
export function SizeHint({ value, stored }: { value: SizeText; stored?: StoredSize }) {
  const hint = exactHint(value, stored);
  return (
    <span className="size-exact" aria-live="polite">
      {hint === '' ? '' : ` ${hint}`}
    </span>
  );
}

interface SizeInputProps {
  /** The id the field's label points at; the unit select is `${id}-unit`. */
  id: string;
  name: string;
  value: SizeText;
  onChange: (value: SizeText) => void;
  /** The stored size the field began from, when it began from one. */
  stored?: StoredSize;
  /** What the amount shows while it is empty. */
  placeholder?: string;
  /** The id of the help under the field; the exact bytes are said there as well. */
  describedBy?: string;
  /** The label of the unit select, for whoever has the page read. */
  unitLabel?: string;
  disabled?: boolean;
}

/**
 * A size typed as an amount and a unit - MiB, GiB or TiB, binary - side by
 * side (PLAN AM.7). The amount takes up to three decimals; parseSize reads it
 * as whole bytes. It is marked invalid while it is not a size - but not while
 * it is as it began from a stored size, which is kept as it is. The exact
 * bytes are for the help under it, through SizeHint.
 */
export function SizeInput({
  id,
  name,
  value,
  onChange,
  stored,
  placeholder,
  describedBy,
  unitLabel = 'Unit',
  disabled = false,
}: SizeInputProps) {
  const invalid = notASize(value) && !unchanged(value, stored);
  return (
    <div className="input-group size-input">
      <input
        id={id}
        className={invalid ? 'form-control is-invalid' : 'form-control'}
        name={name}
        type="text"
        inputMode="decimal"
        autoComplete="off"
        spellCheck={false}
        placeholder={placeholder}
        aria-describedby={describedBy}
        aria-invalid={invalid ? true : undefined}
        disabled={disabled}
        value={value.text}
        onChange={(event) => {
          onChange({ text: event.target.value, unit: value.unit });
        }}
      />
      <select
        id={`${id}-unit`}
        className="form-select size-unit"
        name={`${name}_unit`}
        aria-label={unitLabel}
        disabled={disabled}
        value={value.unit}
        onChange={(event) => {
          onChange({ text: value.text, unit: event.target.value as SizeUnit });
        }}
      >
        {SIZE_UNITS.map(({ unit }) => (
          <option key={unit} value={unit}>
            {unit}
          </option>
        ))}
      </select>
    </div>
  );
}
