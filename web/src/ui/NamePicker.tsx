import { useCallback, useId, useState, type ReactNode } from 'react';

import { api, unwrap } from '../api/client';
import { joinNames, parseNames } from './format';
import { useLoad } from './hooks';
import { reasonOf } from './reason';

// The picker of names (PLAN Goal V): roles, groups or policies chosen from
// the lists the node gives, so that a name is never mistyped. The node still
// judges what is sent: a picker only offers what it was told is there.

/** What a picker chooses among. */
export type NameKind = 'roles' | 'groups' | 'policies';

/** One name the node lists. */
export interface NameOption {
  name: string;
  builtIn: boolean;
}

async function loadNames(kind: NameKind, signal: AbortSignal): Promise<NameOption[]> {
  switch (kind) {
    case 'roles':
      return (await unwrap(api.GET('/roles', { signal }))).map((role) => ({ name: role.name, builtIn: role.built_in }));
    case 'groups':
      return (await unwrap(api.GET('/groups', { signal }))).map((group) => ({ name: group.name, builtIn: false }));
    case 'policies':
      return (await unwrap(api.GET('/policies', { signal }))).map((policy) => ({ name: policy.name, builtIn: policy.built_in }));
  }
}

/** The names of a kind the node lists, read once for the picker. */
export function useNames(kind: NameKind) {
  const load = useCallback((signal: AbortSignal) => loadNames(kind, signal), [kind]);
  return useLoad(load);
}

interface NamePickerProps {
  /** What is chosen, as the field is called: "Roles", "Policies of role ops". */
  label: string;
  kind: NameKind;
  /** The names chosen now. */
  selected: string[];
  onChange: (names: string[]) => void;
  disabled?: boolean;
  /** One line under the label that says what the names are for, read with the field. */
  help?: ReactNode;
  /**
   * What is said in place of the search and the list when the node lists
   * none of the names at all: "No groups yet", with where to make one.
   * Without it, an empty list is said as one in which nothing matches.
   */
  none?: ReactNode;
}

/**
 * Chooses names from the node's list of them: a search, a list of check
 * boxes and the chosen names as chips that can be taken out. A name chosen
 * that the list does not have - held from before, or not to be listed to this
 * caller - is kept and marked, never dropped. When the list cannot be read the
 * names are typed, separated by commas, and it says why.
 */
export function NamePicker({ label, kind, selected, onChange, disabled = false, help, none }: NamePickerProps) {
  const id = useId();
  const helpId = `${id}-help`;
  const helpText =
    help === undefined ? null : (
      <div id={helpId} className="form-text name-picker-help">
        {help}
      </div>
    );
  const describedBy = help === undefined ? undefined : helpId;
  const options = useNames(kind);
  const [filter, setFilter] = useState('');
  const [typed, setTyped] = useState(() => joinNames(selected));

  const toggle = (name: string) => {
    onChange(selected.includes(name) ? selected.filter((item) => item !== name) : [...selected, name]);
  };

  if (options.error !== null) {
    // The list cannot be read: the names are typed, and the node judges them.
    return (
      <div className="field">
        <label className="field">
          <span>{label} (separated by commas)</span>
          <input
            className="form-control"
            spellCheck={false}
            autoCapitalize="none"
            disabled={disabled}
            aria-describedby={describedBy}
            value={typed}
            onChange={(event) => {
              setTyped(event.target.value);
              onChange(parseNames(event.target.value));
            }}
          />
        </label>
        {helpText}
        <span className="form-hint">
          The {kind} could not be listed ({reasonOf(options.error, 'the request failed')}), so type their names.
        </span>
      </div>
    );
  }

  const known = new Set((options.data ?? []).map((option) => option.name));
  const unknown = selected.filter((name) => options.data !== undefined && !known.has(name));
  const shown = (options.data ?? []).filter((option) => option.name.toLowerCase().includes(filter.trim().toLowerCase()));
  // The node lists none at all: there is nothing to search or tick.
  const nothing = none !== undefined && options.data !== undefined && options.data.length === 0;

  return (
    <fieldset className="name-picker field" disabled={disabled} aria-describedby={describedBy}>
      <legend>{label}</legend>
      {helpText}
      {nothing && selected.length === 0 ? null : (
        <div className="chips" aria-label={`${label}: chosen`}>
          {selected.length === 0 ? <span className="form-hint">None chosen.</span> : null}
          {selected.map((name) => (
            <span key={name} className={`chip chip-placed${unknown.includes(name) ? ' chip-unknown' : ''}`}>
              {name}
              {unknown.includes(name) ? <span className="visually-hidden"> (not in the list)</span> : null}
              <button
                type="button"
                className="chip-remove"
                aria-label={`Take ${name} out of ${label}`}
                title={unknown.includes(name) ? 'Not in the list the node gives; take it out' : 'Take it out'}
                onClick={() => {
                  toggle(name);
                }}
              >
                <i className="bi bi-x" aria-hidden="true" />
              </button>
            </span>
          ))}
        </div>
      )}
      {options.loading && options.data === undefined ? (
        <span className="form-hint">Reading the {kind}…</span>
      ) : nothing ? (
        <p className="name-picker-none">{none}</p>
      ) : (
        <>
          <input
            className="form-control form-control-sm"
            type="search"
            aria-label={`Search ${label}`}
            placeholder={`Search ${kind}`}
            spellCheck={false}
            autoCapitalize="none"
            value={filter}
            onChange={(event) => {
              setFilter(event.target.value);
            }}
          />
          <ul className="name-options" aria-label={`${label}: to choose from`}>
            {shown.length === 0 ? <li className="form-hint">No {kind} match.</li> : null}
            {shown.map((option) => (
              <li key={option.name}>
                <label className="check">
                  <input
                    className="form-check-input"
                    type="checkbox"
                    id={`${id}-${option.name}`}
                    checked={selected.includes(option.name)}
                    onChange={() => {
                      toggle(option.name);
                    }}
                  />
                  <span>
                    {option.name}
                    {option.builtIn ? (
                      <>
                        {' '}
                        <span className="badge text-bg-light">built-in</span>
                      </>
                    ) : null}
                  </span>
                </label>
              </li>
            ))}
          </ul>
        </>
      )}
    </fieldset>
  );
}
