import { useState, type FormEvent } from 'react';

import { NamePicker, type NameKind } from './NamePicker';

interface NamesEditorProps {
  /** What the names are, for example "Roles of group ops". */
  label: string;
  /** What they are names of: they are chosen from the node's list of them. */
  kind: NameKind;
  /** The names as they are now. */
  names: string[];
  /** True while a change is being carried out. */
  busy: boolean;
  /** Saves the new names. */
  onSave: (names: string[]) => void;
  /** Leaves the names as they are. */
  onCancel: () => void;
}

/** Edits a list of names (roles, policies), chosen from the node's list of them (PLAN Goal V). */
export function NamesEditor({ label, kind, names, busy, onSave, onCancel }: NamesEditorProps) {
  const [chosen, setChosen] = useState(names);

  const submit = (event: FormEvent) => {
    event.preventDefault();
    onSave(chosen);
  };

  return (
    <form className="form-row names-editor" onSubmit={submit}>
      <NamePicker label={label} kind={kind} selected={chosen} onChange={setChosen} disabled={busy} />
      <button type="submit" className="btn btn-primary" disabled={busy} title="Save the change">
        <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save</span>
      </button>
      <button type="button" className="btn btn-outline-secondary" onClick={onCancel} title="Leave it as it was">
        <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Cancel</span>
      </button>
    </form>
  );
}
