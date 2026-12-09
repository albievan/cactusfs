import { useCallback, useState } from 'react';

import { api, unwrap, type LinkedStatement } from '../api/client';
import { routeHref } from '../router';
import { useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { Fold } from '../ui/sections';

// What is linked to a bucket (PLAN Goal T): the policies whose statements
// name it, the roles that hold them, the groups and users that hold those -
// as the node answers, each part as far as the caller may see. The console
// reckons nothing: which pattern names which bucket is the node's to say.

/** The full resource name of a bucket, and of its objects, as a policy names them. */
export function bucketArn(bucket: string): string {
  return `arn:aws:s3:::${bucket}`;
}

/** A resource name with a button that copies it. */
export function CopyableName({ value, label }: { value: string; label: string }) {
  const [copied, setCopied] = useState(false);
  const canCopy = typeof navigator !== 'undefined' && navigator.clipboard !== undefined;
  return (
    <span className="copyable">
      <code>{value}</code>
      {canCopy ? (
        <button
          type="button"
          className="btn btn-link btn-sm"
          aria-label={`Copy ${label}`}
          title={`Copy ${label}`}
          onClick={() => {
            void navigator.clipboard.writeText(value).then(() => {
              setCopied(true);
            });
          }}
        >
          <i className={`bi ${copied ? 'bi-check2' : 'bi-clipboard'}`} aria-hidden="true" />
        </button>
      ) : null}
    </span>
  );
}

/** What a statement names, in words. */
function reachOf(statement: LinkedStatement): string {
  const keys = statement.objects === 'all' ? 'every object' : statement.objects === 'some' ? 'some objects' : '';
  const parts = [statement.bucket ? 'the bucket' : '', keys].filter((part) => part !== '');
  return parts.join(' and ');
}

export function BucketLinksSection({ bucket }: { bucket: string }) {
  return (
    <Fold title="Linked to" what="the policies, roles, groups and users linked to this bucket">
      <BucketLinksBody bucket={bucket} />
    </Fold>
  );
}

function BucketLinksBody({ bucket }: { bucket: string }) {
  const load = useCallback(
    (signal: AbortSignal) => unwrap(api.GET('/buckets/{bucket}/links', { params: { path: { bucket } }, signal })),
    [bucket],
  );
  const links = useLoad(load);
  if (links.loading && links.data === undefined) {
    return <Loading />;
  }
  if (links.data === undefined) {
    return <ProblemNotice error={links.error} />;
  }
  const { policies, roles, groups, users } = links.data;
  const hidden = 'Not shown: you may not list them.';
  return (
    <div className="bucket-links">
      <p className="form-hint">
        The policies whose statements name this bucket or its objects, and who holds them. A link says that a statement
        is about the bucket, not what it allows: a Deny may outweigh an Allow, and a condition may not hold.{' '}
        <a href={routeHref(['access'])}>Who may do this?</a> answers what is allowed.
      </p>

      <h4 className="h6">Policies ({policies.length})</h4>
      {policies.length === 0 ? (
        <p className="form-hint">No policy names this bucket.</p>
      ) : (
        <ul className="link-list">
          {policies.map((policy) => (
            <li key={policy.name}>
              <a href={routeHref(['policies'])}>{policy.name}</a>
              {policy.built_in ? <span className="badge text-bg-light ms-1">built-in</span> : null}
              <ul>
                {policy.statements.map((statement) => (
                  <li key={statement.index}>
                    <span className={statement.effect === 'Deny' ? 'text-danger' : undefined}>{statement.effect}</span>{' '}
                    {statement.actions.join(', ')} on {reachOf(statement)}
                    {statement.sid === undefined ? '' : ` (${statement.sid})`}
                    {statement.conditional ? <span className="form-hint"> - when its conditions hold</span> : null}
                    <div className="form-hint">
                      {statement.resources.map((resource) => (
                        <code key={resource} className="me-2">
                          {resource}
                        </code>
                      ))}
                    </div>
                  </li>
                ))}
              </ul>
            </li>
          ))}
        </ul>
      )}

      <h4 className="h6">Roles{links.data.roles_included ? ` (${String(roles.length)})` : ''}</h4>
      {!links.data.roles_included ? (
        <p className="form-hint">{hidden}</p>
      ) : roles.length === 0 ? (
        <p className="form-hint">No role holds those policies.</p>
      ) : (
        <ul className="link-list">
          {roles.map((role) => (
            <li key={role.name}>
              <a href={routeHref(['roles', role.name])}>{role.name}</a>{' '}
              <span className="form-hint">holds {role.policies.join(', ')}</span>
            </li>
          ))}
        </ul>
      )}

      <h4 className="h6">Groups{links.data.groups_included ? ` (${String(groups.length)})` : ''}</h4>
      {!links.data.groups_included ? (
        <p className="form-hint">{hidden}</p>
      ) : groups.length === 0 ? (
        <p className="form-hint">No group holds those roles.</p>
      ) : (
        <ul className="link-list">
          {groups.map((group) => (
            <li key={group.name}>
              <a href={routeHref(['groups'])}>{group.name}</a> <span className="form-hint">holds {group.roles.join(', ')}</span>
            </li>
          ))}
        </ul>
      )}

      <h4 className="h6">Users{links.data.users_included ? ` (${String(users.length)})` : ''}</h4>
      {!links.data.users_included ? (
        <p className="form-hint">{hidden}</p>
      ) : users.length === 0 ? (
        <p className="form-hint">No user holds those roles.</p>
      ) : (
        <ul className="link-list">
          {users.map((user) => (
            <li key={user.name}>
              <a href={routeHref(['users', user.name])}>{user.name}</a>
              {user.disabled ? <span className="badge text-bg-secondary ms-1">disabled</span> : null}{' '}
              <span className="form-hint">
                {[
                  user.roles.length > 0 ? `role ${user.roles.join(', ')}` : '',
                  user.groups.length > 0 ? `through group ${user.groups.join(', ')}` : '',
                ]
                  .filter((part) => part !== '')
                  .join('; ')}
              </span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
