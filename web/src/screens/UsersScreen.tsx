import { useId, useState, type FormEvent } from 'react';

import { api, unwrap, type User } from '../api/client';
import { routeHref } from '../router';
import { formatTime, joinNames } from '../ui/format';
import { FormSection } from '../ui/FormSection';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { NamePicker } from '../ui/NamePicker';
import { ProblemNotice } from '../ui/ProblemNotice';
import { SecretInput } from '../ui/SecretInput';
import { ownedNotStopped, RULES_NOT_STOPPED_ON_REVOKE, RULES_NOT_STOPPED_ON_SAVE } from '../ui/transforms';
import { parseSize } from '../ui/size';
import {
  defaultLimitWords,
  explainLimitUnavailable,
  GROUPS_HELP,
  LIMITS_LEAD,
  MaxUploadField,
  NO_SIZE,
  NoGroups,
  ROLES_HELP,
  useDefaultUploadLimit,
} from '../ui/userHelp';
import { atVersion, ifMatch } from '../ui/version';

function loadUsers() {
  return unwrap(api.GET('/users'));
}

/** The users: list them and create one. A user is changed on its own screen. */
export function UsersScreen() {
  const id = useId();
  const users = useLoad(loadUsers);
  const action = useAction();
  const [name, setName] = useState('');
  const [password, setPassword] = useState('');
  const [email, setEmail] = useState('');
  const [roles, setRoles] = useState<string[]>([]);
  const [groups, setGroups] = useState<string[]>([]);
  const [limit, setLimit] = useState(NO_SIZE);
  const defaultLimit = useDefaultUploadLimit();
  // Whether the last create named a limit: only then is a 503 said to be of the level.
  const [namedLimit, setNamedLimit] = useState(false);

  const create = (event: FormEvent) => {
    event.preventDefault();
    // Empty, the deployment's default holds: nothing is sent. Otherwise the
    // bytes typed, or - when they are not a size - the rule, before anything is sent.
    let maxUploadBytes: number | undefined;
    if (limit.text.trim() !== '') {
      try {
        maxUploadBytes = parseSize(limit.text, limit.unit);
      } catch (error) {
        action.fail(error);
        return;
      }
    }
    setNamedLimit(maxUploadBytes !== undefined);
    void action.run(async () => {
      await unwrap(
        api.POST('/users', {
          body: {
            name,
            roles,
            groups,
            // Without a password the user cannot sign in to the console.
            password: password === '' ? undefined : password,
            email: email.trim() === '' ? undefined : email.trim(),
            max_upload_bytes: maxUploadBytes,
          },
        }),
      );
      setName('');
      setPassword('');
      setEmail('');
      setRoles([]);
      setGroups([]);
      setLimit(NO_SIZE);
      users.reload();
    });
  };

  return (
    <>
      <h1>Users</h1>
      <ProblemNotice
        error={action.error ?? users.error}
        explain={action.error !== null && namedLimit ? explainLimitUnavailable : undefined}
      />

      <section className="card card-body panel" aria-labelledby="create-user">
        <h2 id="create-user">Create a user</h2>
        <form className="user-form" onSubmit={create}>
          <FormSection title="Account" lead="The name the user signs in with and is known by.">
            <div className="form-section-pair">
              <div className="field">
                <label className="field-label" htmlFor={`${id}-name`}>
                  User name
                </label>
                <input
                  id={`${id}-name`}
                  className="form-control"
                  name="name"
                  required
                  autoCapitalize="none"
                  spellCheck={false}
                  autoComplete="off"
                  aria-describedby={`${id}-name-help`}
                  value={name}
                  onChange={(event) => {
                    setName(event.target.value);
                  }}
                />
                <div id={`${id}-name-help`} className="form-text">
                  Up to 64 letters, digits and + = , . @ _ -, starting with a letter or digit. It cannot be changed later.
                </div>
              </div>
            </div>
          </FormSection>
          <FormSection title="Access" lead="What the user may do, through their roles and the groups they are in.">
            <div className="form-section-pair form-section-pickers">
              <NamePicker label="Roles" kind="roles" selected={roles} onChange={setRoles} help={ROLES_HELP} />
              <NamePicker
                label="Groups"
                kind="groups"
                selected={groups}
                onChange={setGroups}
                help={GROUPS_HELP}
                none={<NoGroups />}
              />
            </div>
          </FormSection>
          <FormSection title="Sign-in" lead="How the user signs in to the console. Both are optional.">
            <div className="form-section-pair">
              <div className="field">
                <label className="field-label" htmlFor={`${id}-password`}>
                  Password
                </label>
                <SecretInput
                  id={`${id}-password`}
                  name="password"
                  value={password}
                  onChange={setPassword}
                  describedBy={`${id}-password-help`}
                />
                <div id={`${id}-password-help`} className="form-text">
                  At least 12 characters. Without one the user cannot sign in to the console; API keys still work.
                </div>
              </div>
              <div className="field">
                <label className="field-label" htmlFor={`${id}-email`}>
                  Email
                </label>
                <input
                  id={`${id}-email`}
                  className="form-control"
                  name="email"
                  type="email"
                  autoComplete="off"
                  maxLength={254}
                  aria-describedby={`${id}-email-help`}
                  value={email}
                  onChange={(event) => {
                    setEmail(event.target.value);
                  }}
                />
                <div id={`${id}-email-help`} className="form-text">
                  Where a link to reset the password is sent. Leave empty for none.
                </div>
              </div>
            </div>
          </FormSection>
          <FormSection title="Limits" lead={LIMITS_LEAD}>
            <div className="form-section-pair">
              <MaxUploadField
                id={`${id}-limit`}
                value={limit}
                onChange={setLimit}
                defaultBytes={defaultLimit}
                help={`Optional. Leave empty for ${defaultLimitWords(defaultLimit)}.`}
              />
            </div>
          </FormSection>
          <div className="form-save">
            <div className="form-actions d-flex flex-wrap gap-2">
              <button type="submit" className="btn btn-primary" disabled={action.busy} title="Create this user">
                <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Create user</span>
              </button>
            </div>
          </div>
        </form>
      </section>

      <section className="card card-body panel" aria-labelledby="user-list">
        <h2 id="user-list">All users</h2>
        {users.loading ? <Loading /> : null}
        {users.data !== undefined && users.data.length === 0 ? <p>There are no users yet.</p> : null}
        {users.data !== undefined && users.data.length > 0 ? (
          <table className="table table-hover align-middle grid">
            <thead>
              <tr>
                <th scope="col">Actions</th>
                <th scope="col">Name</th>
                <th scope="col">Roles</th>
                <th scope="col">Groups</th>
                <th scope="col">Status</th>
                <th scope="col">Console password</th>
                <th scope="col">Email</th>
                <th scope="col">Created</th>
              </tr>
            </thead>
            <tbody>
              {users.data.map((user) => (
                <tr key={user.name}>
                  <td data-label="Actions" className="row-actions-cell">
                    <UserRowActions user={user} onChanged={users.reload} />
                  </td>
                  <td data-label="Name">
                    <a
                      className="btn btn-link-row"
                      href={routeHref(['users', user.name])}
                      title="Open this user: roles, groups, password and API keys"
                    >
                      <i className="bi bi-person" aria-hidden="true" />
                      {user.name}
                    </a>
                  </td>
                  <td data-label="Roles">{joinNames(user.roles) || '-'}</td>
                  <td data-label="Groups">{joinNames(user.groups) || '-'}</td>
                  <td data-label="Status">{user.disabled ? 'Disabled' : 'Enabled'}</td>
                  <td data-label="Console password">{user.has_password ? 'Set' : 'Not set'}</td>
                  <td data-label="Email" className="text-break">{user.email ?? '-'}</td>
                  <td data-label="Created">{formatTime(user.created_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        ) : null}
      </section>
    </>
  );
}

type RowAsk = 'revoke' | 'delete' | null;

/**
 * The compact actions of a user's row (PLAN Goal Y): enable or disable,
 * revoke - end every console session and delete every API key - and delete.
 * Revoke and delete ask first. What the node answers is said on the row.
 */
function UserRowActions({ user, onChanged }: { user: User; onChanged: () => void }) {
  const action = useAction();
  const [asking, setAsking] = useState<RowAsk>(null);
  const [said, setSaid] = useState('');

  const toggle = () => {
    setSaid('');
    void action.run(async () => {
      // The user as they are now, not as the list showed them when it was
      // loaded: only the status is turned over, so that roles or groups
      // another administrator changed since are not written back.
      // At the version read (PLAN Goal AA): a change that comes between
      // the read and the write is read again, not written over.
      // Made, but the user's name transformations not turned off yet (503
      // OwnedNotStopped): said with the change, not as a failure.
      let notStopped = false;
      try {
        await atVersion(
          () => unwrap(api.GET('/users/{name}', { params: { path: { name: user.name } } })),
          async (current) => {
            await unwrap(
              api.PUT('/users/{name}', {
                params: { path: { name: user.name }, header: ifMatch(current.version) },
                body: { roles: current.roles, groups: current.groups, disabled: !user.disabled },
              }),
            );
          },
        );
      } catch (error) {
        if (!ownedNotStopped(error)) {
          throw error;
        }
        notStopped = true;
      }
      setSaid(
        (user.disabled ? `Enabled ${user.name}.` : `Disabled ${user.name}; their sessions are ended.`) +
          (notStopped ? ` ${RULES_NOT_STOPPED_ON_SAVE}` : ''),
      );
      onChanged();
    });
  };

  const revoke = () => {
    setAsking(null);
    setSaid('');
    void action.run(async () => {
      const done = await unwrap(
        api.POST('/users/{name}/revoke', {
          params: { path: { name: user.name } },
          // The request has no body, and says it is JSON all the same, as every POST of the API must.
          headers: { 'Content-Type': 'application/json' },
        }),
      );
      const keys = done.keys_revoked.length;
      setSaid(
        `Revoked: ${done.sessions_ended ? 'every session ended' : 'no sessions to end'}, ${String(keys)} API key${keys === 1 ? '' : 's'} deleted` +
          (done.keys_left.length > 0 ? `; ${String(done.keys_left.length)} could not be deleted - revoke again.` : '.') +
          (done.transformations_not_stopped === true ? ` But ${RULES_NOT_STOPPED_ON_REVOKE}.` : ''),
      );
      onChanged();
    });
  };

  const remove = () => {
    setAsking(null);
    setSaid('');
    void action.run(async () => {
      await unwrap(api.DELETE('/users/{name}', { params: { path: { name: user.name } } }));
      onChanged();
    });
  };

  if (asking !== null) {
    const question = asking === 'revoke' ? `Revoke ${user.name}: end every session and delete every API key?` : `Delete user ${user.name}?`;
    return (
      <span className="row-actions row-confirm" role="group" aria-label={question}>
        <span className="confirm-question">{question}</span>
        <button
          type="button"
          className="btn btn-sm btn-danger"
          onClick={asking === 'revoke' ? revoke : remove}
          title="Do it: this cannot be undone"
        >
          Yes
        </button>
        <button
          type="button"
          className="btn btn-sm btn-outline-secondary"
          onClick={() => {
            setAsking(null);
          }}
        >
          No
        </button>
      </span>
    );
  }

  return (
    <span className="row-actions">
      <span className="btn-group btn-group-sm" role="group" aria-label={`Actions for ${user.name}`}>
        <button
          type="button"
          className="btn btn-outline-secondary"
          disabled={action.busy}
          onClick={toggle}
          aria-label={user.disabled ? `Enable ${user.name}` : `Disable ${user.name}`}
          title={user.disabled ? 'Enable this user' : 'Disable this user: they cannot sign in or use their keys until enabled'}
        >
          <i className={user.disabled ? 'bi bi-toggle-off' : 'bi bi-toggle-on'} aria-hidden="true" />
        </button>
        <button
          type="button"
          className="btn btn-outline-warning"
          disabled={action.busy}
          onClick={() => {
            setAsking('revoke');
          }}
          aria-label={`Revoke ${user.name}`}
          title="Revoke: end every console session of this user and delete every API key of theirs"
        >
          <i className="bi bi-shield-x" aria-hidden="true" />
        </button>
        <button
          type="button"
          className="btn btn-outline-danger"
          disabled={action.busy}
          onClick={() => {
            setAsking('delete');
          }}
          aria-label={`Delete ${user.name}`}
          title="Delete this user"
        >
          <i className="bi bi-trash" aria-hidden="true" />
        </button>
      </span>
      <ProblemNotice error={action.error} />
      <span className="form-hint" role="status">
        {said}
      </span>
    </span>
  );
}
