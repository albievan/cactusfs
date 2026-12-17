import { useState } from 'react';

interface SecretInputProps {
  /** The id the field's label points at. */
  id: string;
  name: string;
  value: string;
  onChange: (value: string) => void;
  /** The id of the help under the field. */
  describedBy?: string;
  autoComplete?: string;
}

/**
 * A password field with an eye at its right that shows and hides what was
 * typed, as on the sign-in screen (PLAN AN.1). It is hidden again only when
 * the eye is pressed again; nothing is kept anywhere but in the field.
 */
export function SecretInput({ id, name, value, onChange, describedBy, autoComplete = 'new-password' }: SecretInputProps) {
  const [shown, setShown] = useState(false);
  return (
    <div className="secret-input">
      <input
        id={id}
        className="form-control"
        name={name}
        type={shown ? 'text' : 'password'}
        autoComplete={autoComplete}
        spellCheck={false}
        autoCapitalize="none"
        aria-describedby={describedBy}
        value={value}
        onChange={(event) => {
          onChange(event.target.value);
        }}
      />
      <button
        type="button"
        className="secret-eye"
        aria-label="Show the password"
        aria-pressed={shown}
        aria-controls={id}
        title={shown ? 'Hide the password' : 'Show the password'}
        onClick={() => {
          setShown((now) => !now);
        }}
      >
        <i className={shown ? 'bi bi-eye-slash' : 'bi bi-eye'} aria-hidden="true" />
      </button>
    </div>
  );
}
