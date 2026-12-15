import { useCallback, useState, type FormEvent } from 'react';

import { api, unwrap, type User } from '../api/client';
import { navigate, routeHref } from '../router';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatTime } from '../ui/format';
import { useAction, useLoad, type Action } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { NamePicker } from '../ui/NamePicker';
import { ProblemNotice } from '../ui/ProblemNotice';
import { ownedNotStopped, RULES_NOT_STOPPED_ON_SAVE } from '../ui/transforms';
import { changedMeanwhile, ifMatch } from '../ui/version';
import { ApiKeys } from './ApiKeys';
import { UserPolicies } from './UserPolicies';

interface UserScreenProps {
  /** The name of the user. */
  name: string;
}

/** One user: change roles, groups, status and password, delete, and manage API keys. */
export function UserScreen({ name }: UserScreenProps) {
  const load = useCallback(() => unwrap(api.GET('/users/{name}', { params: { path: { name } } })), [name]);
  const user = useLoad(load);
  const action = useAction();
  // Said by the form, kept here: the form is made anew when the user is
  // read again after it saved. Empty until a save was made.
  const [said, setSaid] = useState('');

  const remove = () => {
    void action.run(async () => {
      await unwrap(api.DELETE('/users/{name}', { params: { path: { name } } }));
      navigate(routeHref(['users']));
    });
  };

  return (
    <>
      <h1>User {name}</h1>
      <p>
        <a className="btn btn-outline-secondary btn-sm" href={routeHref(['users'])} title="Back to the list of users">
          <i className="bi bi-arrow-left" aria-hidden="true" /> <span className="btn-text">All users</span>
        </a>{' '}
        <a
          className="btn btn-outline-secondary btn-sm"
          href={routeHref(['access'], { user: name })}
          title={`Ask what the authorizer decides for ${name}, and why`}
        >
          <i className="bi bi-person-check" aria-hidden="true" />{' '}
          <span className="btn-text">What may {name} do?</span>
        </a>
      </p>
      <ProblemNotice error={action.error ?? user.error} />

      <section className="card card-body panel" aria-labelledby="edit-user">
        <h2 id="edit-user">Settings</h2>
        {user.loading ? <Loading /> : null}
        {user.data === undefined ? null : (
          <>
            {/* A fresh form whenever the user is read again at another version. */}
            <UserForm
              key={user.data.version ?? user.data.roles.join('\n')}
              user={user.data}
              action={action}
              onReload={user.reload}
              said={said}
              onSaved={(words) => {
                setSaid(words);
                if (words !== '') {
                  // Read again, so that the rest of the screen - the
                  // policies - goes on from the user's new version.
                  user.reload();
                }
              }}
            />
            <div className="danger-zone">
              <ConfirmButton
                label="Delete user"
                question={`Delete user ${name}?`}
                disabled={action.busy}
                onConfirm={remove}
              />
            </div>
          </>
        )}
      </section>

      {user.data === undefined ? null : (
        <section className="card card-body panel" aria-labelledby="user-policies">
          <h2 id="user-policies">Policies</h2>
          <UserPolicies key={user.data.version} user={user.data} onChanged={user.reload} />
        </section>
      )}

      <ApiKeys user={name} />
    </>
  );
}

interface UserFormProps {
  user: User;
  action: Action;
  /** Reads the user again. */
  onReload: () => void;
  /** What is said of the last save: empty until one was made. */
  said: string;
  /** Called with '' when a save begins, and with what is said of it when it was made. */
  onSaved: (words: string) => void;
}

function UserForm({ user, action, onReload, said, onSaved }: UserFormProps) {
  const [saved, setSaved] = useState(user);
  const [roles, setRoles] = useState(user.roles);
  const [groups, setGroups] = useState(user.groups);
  const [disabled, setDisabled] = useState(user.disabled);
  const [password, setPassword] = useState('');
  const [email, setEmail] = useState(user.email ?? '');

  const save = (event: FormEvent) => {
    event.preventDefault();
    onSaved('');
    void action.run(async () => {
      // Made from the user as this form read them (PLAN Goal AA): changed by
      // somebody else since, it is refused, and the user is read again.
      const changed = await unwrap(
        api.PUT('/users/{name}', {
          params: { path: { name: user.name }, header: ifMatch(saved.version) },
          body: {
            roles,
            groups,
            disabled,
            // An empty field leaves the password as it is.
            password: password === '' ? undefined : password,
            // Sent only when changed; an empty field then removes the address.
            email: email.trim() === (saved.email ?? '') ? undefined : email.trim(),
          },
        }),
      ).catch((error: unknown) => {
        if (changedMeanwhile(error)) {
          onReload();
        }
        // Made - a password set, the user disabled - but their name
        // transformations not turned off yet (503 OwnedNotStopped): the
        // change is said as made, and the user is read again.
        if (ownedNotStopped(error)) {
          return undefined;
        }
        throw error;
      });
      if (changed === undefined) {
        setPassword('');
        onSaved(`Saved. ${RULES_NOT_STOPPED_ON_SAVE}`);
        return;
      }
      setSaved(changed);
      setEmail(changed.email ?? '');
      setRoles(changed.roles);
      setGroups(changed.groups);
      setDisabled(changed.disabled);
      setPassword('');
      onSaved('Saved.');
    });
  };

  return (
    <form className="form-grid" onSubmit={save}>
      <NamePicker label="Roles" kind="roles" selected={roles} onChange={setRoles} />
      <NamePicker label="Groups" kind="groups" selected={groups} onChange={setGroups} />
      <label className="field">
        <span>New console password (leave empty to keep the current one)</span>
        <input
          className="form-control"
          name="password"
          type="password"
          autoComplete="new-password"
          value={password}
          onChange={(event) => {
            setPassword(event.target.value);
          }}
        />
      </label>
      <label className="field">
        <span>Email address (where a link to reset the password is sent; empty for none)</span>
        <input
          className="form-control"
          name="email"
          type="email"
          autoComplete="off"
          maxLength={254}
          value={email}
          onChange={(event) => {
            setEmail(event.target.value);
          }}
        />
      </label>
      <label className="check">
        <input
          className="form-check-input"
          name="disabled"
          type="checkbox"
          checked={disabled}
          onChange={(event) => {
            setDisabled(event.target.checked);
          }}
        />
        <span>Disabled</span>
      </label>
      <dl className="facts">
        <dt>Console password</dt>
        <dd>{saved.has_password ? 'Set' : 'Not set'}</dd>
        <dt>Created</dt>
        <dd>{formatTime(saved.created_at)}</dd>
      </dl>
      <div className="form-actions d-flex flex-wrap gap-2">
        <button type="submit" className="btn btn-primary" disabled={action.busy} title="Save the changes">
          <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save changes</span>
        </button>
        <span role="status">{said}</span>
      </div>
    </form>
  );
}
