import { useState } from 'react';

import { api, unwrap, type User } from '../api/client';
import { navigate, routeHref } from '../router';
import { formatTime, joinNames } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { formatSize } from '../ui/size';
import { ownedNotStopped, RULES_NOT_STOPPED_ON_REVOKE, RULES_NOT_STOPPED_ON_SAVE } from '../ui/transforms';
import { useDefaultUploadLimit } from '../ui/userHelp';
import { atVersion, ifMatch } from '../ui/version';
import { AllApiKeys } from './AllApiKeys';

function loadUsers() {
  return unwrap(api.GET('/users'));
}

/** The tabs of the Users screen (PLAN AP.7): the users, and every API key. */
export type UsersTab = 'users' | 'keys';

/** The address of the page that makes a user (PLAN AP.7): a query, so that no user's name is shadowed. */
export const NEW_USER_HREF = '#/users?new';

/** What the Last sign-in column says of a user with none recorded (ADR-0047). */
export const NO_SIGN_IN_RECORDED = 'Not recorded (recorded from 0.12.0)';

interface UsersScreenProps {
  /** The tab shown: `#/users` or `#/users?tab=keys`. */
  tab?: UsersTab;
  /** The user just made on the new-user page, said above the list and marked in it; none for nobody. */
  created?: string;
}

/**
 * The users (PLAN AP.7): two tabs, Users and API keys. The Users tab is the
 * list of users with an "Add user" button above it, which opens the page
 * that makes one; a user is changed on its own screen. The API keys tab
 * lists every key of the deployment.
 */
export function UsersScreen({ tab = 'users', created }: UsersScreenProps) {
  return (
    <>
      <h1>Users</h1>
      <UsersTabs current={tab} />
      {tab === 'keys' ? <AllApiKeys /> : <UserList created={created} />}
    </>
  );
}

/** The tabs over the Users screen, as links: each is a place of its own, and the back button goes between them. */
function UsersTabs({ current }: { current: UsersTab }) {
  const tabs: { tab: UsersTab; label: string; href: string; icon: string }[] = [
    { tab: 'users', label: 'Users', href: routeHref(['users']), icon: 'bi-people' },
    { tab: 'keys', label: 'API keys', href: routeHref(['users'], { tab: 'keys' }), icon: 'bi-key' },
  ];
  return (
    <nav className="users-tabs mb-3" aria-label="Users pages">
      <ul className="nav nav-tabs">
        {tabs.map((one) => (
          <li className="nav-item" key={one.tab}>
            <a
              className={one.tab === current ? 'nav-link active' : 'nav-link'}
              href={one.href}
              aria-current={one.tab === current ? 'page' : undefined}
            >
              <i className={`bi ${one.icon}`} aria-hidden="true" /> {one.label}
            </a>
          </li>
        ))}
      </ul>
    </nav>
  );
}

/** The last sign-in of a user: the local date and time, the UTC time in its title; "-" when none is recorded. */
function LastSignIn({ at }: { at: string | undefined }) {
  const time = at === undefined ? undefined : new Date(at);
  if (at === undefined || time === undefined || Number.isNaN(time.getTime())) {
    return <span title={NO_SIGN_IN_RECORDED}>-</span>;
  }
  const utc = `${time.toISOString().slice(0, 19).replace('T', ' ')} UTC`;
  return (
    <time dateTime={at} title={utc}>
      {formatTime(at)}
    </time>
  );
}

/** A user's max upload: their own limit, or the deployment's default - with its figure where it can be read. */
function maxUploadOf(user: User, defaultBytes: number | undefined): string {
  if (user.max_upload_bytes !== undefined && user.max_upload_bytes > 0) {
    return formatSize(user.max_upload_bytes);
  }
  return defaultBytes === undefined ? 'Default' : `Default (${formatSize(defaultBytes)})`;
}

/** The list of users, with "Add user" above it, and what was just made said above both. */
function UserList({ created }: { created: string | undefined }) {
  const users = useLoad(loadUsers);
  // The deployment's default, for the users without a limit of their own; a
  // caller who may not read it (403) is shown "Default" without a figure.
  const defaultLimit = useDefaultUploadLimit();

  return (
    <>
      {created === undefined ? null : (
        <div className="alert alert-success notice d-flex align-items-start gap-2" role="status">
          <p className="notice-title flex-grow-1 mb-0">
            Created user <strong>{created}</strong>.
          </p>
          <button
            type="button"
            className="btn-close"
            aria-label="Dismiss"
            title="Dismiss this message"
            onClick={() => {
              navigate(routeHref(['users']));
            }}
          />
        </div>
      )}
      <ProblemNotice error={users.error} />
      <div className="d-flex flex-wrap gap-2 mb-3">
        <a className="btn btn-primary" href={NEW_USER_HREF} title="Create a user: account, access, sign-in and limits">
          <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Add user</span>
        </a>
      </div>

      <section className="card card-body panel" aria-labelledby="user-list">
        <h2 id="user-list">All users</h2>
        {users.loading ? <Loading /> : null}
        {users.data !== undefined && users.data.length === 0 ? <p>There are no users yet.</p> : null}
        {users.data !== undefined && users.data.length > 0 ? (
          // Ten columns: the short ones are not broken inside a word, and the
          // grid scrolls sideways inside its panel where the panel is narrower.
          <div className="table-responsive">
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
                  <th scope="col">Max upload</th>
                  <th scope="col">Last sign-in</th>
                  <th scope="col">Created</th>
                </tr>
              </thead>
              <tbody>
                {users.data.map((user) => (
                  <tr
                    key={user.name}
                    className={user.name === created ? 'grid-chosen' : undefined}
                    aria-current={user.name === created ? 'true' : undefined}
                  >
                    <td data-label="Actions" className="row-actions-cell">
                      <UserRowActions user={user} onChanged={users.reload} />
                    </td>
                    <td data-label="Name" className="text-nowrap">
                      <a
                        className="btn btn-link-row"
                        href={routeHref(['users', user.name])}
                        title="Open this user: roles, groups, password and API keys"
                      >
                        <i className="bi bi-person" aria-hidden="true" />
                        {user.name}
                      </a>
                      {user.name === created ? <span className="badge text-bg-success ms-1">New</span> : null}
                    </td>
                    <td data-label="Roles" className="grid-words">
                      {joinNames(user.roles) || '-'}
                    </td>
                    <td data-label="Groups" className="grid-words">
                      {joinNames(user.groups) || '-'}
                    </td>
                    <td data-label="Status" className="text-nowrap">
                      {user.disabled ? 'Disabled' : 'Enabled'}
                    </td>
                    <td data-label="Console password" className="text-nowrap">
                      {user.has_password ? 'Set' : 'Not set'}
                    </td>
                    <td data-label="Email" className="text-break">{user.email ?? '-'}</td>
                    <td data-label="Max upload" className="text-nowrap">
                      {maxUploadOf(user, defaultLimit)}
                    </td>
                    <td data-label="Last sign-in" className="text-nowrap">
                      <LastSignIn at={user.last_sign_in_at} />
                    </td>
                    <td data-label="Created" className="text-nowrap">
                      {formatTime(user.created_at)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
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
