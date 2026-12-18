import { formatExactBytes } from './format';
import { parseSize, SIZE_UNITS, type SizeUnit } from './size';

/** A size as typed: an amount, and its unit. */
export interface SizeText {
  text: string;
  unit: SizeUnit;
}

interface SizeInputProps {
  /** The id the field's label points at; the unit select is `${id}-unit`. */
  id: string;
  name: string;
  value: SizeText;
  onChange: (value: SizeText) => void;
  /** What the amount shows while it is empty. */
  placeholder?: string;
  /** The id of the help under the field; the exact bytes are said there as well. */
  describedBy?: string;
  /** The label of the unit select, for whoever has the page read. */
  unitLabel?: string;
  disabled?: boolean;
}

/**
 * The exact bytes a size typed is, for the hint under its field (PLAN AM.7):
 * "= 1,048,576 bytes", nothing while the field is empty, and the rule when
 * the amount is not a size.
 */
export function exactHint(value: SizeText): string {
  if (value.text.trim() === '') {
    return '';
  }
  try {
    return `= ${formatExactBytes(parseSize(value.text, value.unit))}`;
  } catch {
    return 'Not a size: digits, "." as the point and at most three after it, from 1 byte to 5 TiB.';
  }
}

/**
 * A size typed as an amount and a unit - MiB, GiB or TiB, binary - side by
 * side (PLAN AM.7). The amount takes up to three decimals; parseSize reads it
 * as whole bytes. The exact bytes are for the help under it, through
 * exactHint.
 */
export function SizeInput({
  id,
  name,
  value,
  onChange,
  placeholder,
  describedBy,
  unitLabel = 'Unit',
  disabled = false,
}: SizeInputProps) {
  return (
    <div className="input-group size-input">
      <input
        id={id}
        className="form-control"
        name={name}
        type="text"
        inputMode="decimal"
        autoComplete="off"
        spellCheck={false}
        placeholder={placeholder}
        aria-describedby={describedBy}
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
