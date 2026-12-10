import { useState, type FormEvent } from 'react';

import { api, unwrap } from '../api/client';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatTime, joinNames } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { NamePicker } from '../ui/NamePicker';
import { NamesEditor } from '../ui/NamesEditor';
import { ProblemNotice } from '../ui/ProblemNotice';
import { changedMeanwhile, ifMatch } from '../ui/version';

function loadGroups() {
  return unwrap(api.GET('/groups'));
}

/** The groups: a group gives its roles to every user in it. */
export function GroupsScreen() {
  const groups = useLoad(loadGroups);
  const action = useAction();
  const [name, setName] = useState('');
  const [roles, setRoles] = useState<string[]>([]);
  const [editing, setEditing] = useState<string | null>(null);

  const create = (event: FormEvent) => {
    event.preventDefault();
    void action.run(async () => {
      await unwrap(api.POST('/groups', { body: { name, roles } }));
      setName('');
      setRoles([]);
      groups.reload();
    });
  };

  // A change is made from the group as the list showed it (PLAN Goal AA):
  // changed by somebody else since, the node refuses it, and the list is
  // read again to show what the group is now.
  const save = (group: string, version: string | undefined, newRoles: string[]) => {
    void action.run(async () => {
      try {
        await unwrap(
          api.PUT('/groups/{name}', { params: { path: { name: group }, header: ifMatch(version) }, body: { roles: newRoles } }),
        );
      } catch (error) {
        if (changedMeanwhile(error)) {
          groups.reload();
        }
        throw error;
      }
      setEditing(null);
      groups.reload();
    });
  };

  const remove = (group: string) => {
    void action.run(async () => {
      await unwrap(api.DELETE('/groups/{name}', { params: { path: { name: group } } }));
      groups.reload();
    });
  };

  return (
    <>
      <h1>Groups</h1>
      <ProblemNotice error={action.error ?? groups.error} />

      <section className="card card-body panel" aria-labelledby="create-group">
        <h2 id="create-group">Create a group</h2>
        <form className="form-row" onSubmit={create}>
          <label className="field">
            <span>Group name</span>
            <input
              className="form-control"
              name="name"
              required
              autoCapitalize="none"
              spellCheck={false}
              value={name}
              onChange={(event) => {
                setName(event.target.value);
              }}
            />
          </label>
          <NamePicker label="Roles" kind="roles" selected={roles} onChange={setRoles} />
          <button type="submit" className="btn btn-primary" disabled={action.busy} title="Create this group">
            <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Create group</span>
          </button>
        </form>
      </section>

      <section className="card card-body panel" aria-labelledby="group-list">
        <h2 id="group-list">All groups</h2>
        {groups.loading ? <Loading /> : null}
        {groups.data !== undefined && groups.data.length === 0 ? <p>There are no groups yet.</p> : null}
        {groups.data !== undefined && groups.data.length > 0 ? (
          <table className="table table-hover align-middle grid">
            <thead>
              <tr>
                <th scope="col">Name</th>
                <th scope="col">Roles</th>
                <th scope="col">Created</th>
                <th scope="col">Actions</th>
              </tr>
            </thead>
            <tbody>
              {groups.data.map((group) => (
                <tr key={group.name}>
                  <td data-label="Name">{group.name}</td>
                  <td data-label="Roles">
                    {editing === group.name ? (
                      <NamesEditor
                        label={`Roles of group ${group.name}`}
                        kind="roles"
                        names={group.roles}
                        busy={action.busy}
                        onSave={(names) => {
                          save(group.name, group.version, names);
                        }}
                        onCancel={() => {
                          setEditing(null);
                        }}
                      />
                    ) : (
                      joinNames(group.roles) || '-'
                    )}
                  </td>
                  <td data-label="Created">{formatTime(group.created_at)}</td>
                  <td data-label="Actions">
                    <span className="d-flex flex-wrap gap-2">
                      <button
                        type="button"
                        className="btn btn-outline-secondary"
                        aria-label={`Edit group ${group.name}`}
                        onClick={() => {
                          setEditing(group.name);
                        }}
                        title="Change this"
                      >
                        <i className="bi bi-pencil" aria-hidden="true" /> <span className="btn-text">Edit</span>
                      </button>
                      <ConfirmButton
                        label="Delete"
                        question={`Delete group ${group.name}?`}
                        disabled={action.busy}
                        onConfirm={() => {
                          remove(group.name);
                        }}
                      />
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        ) : null}
      </section>
    </>
  );
}
