import { useState } from 'react';

import { api, unwrap, type User } from '../api/client';
import { routeHref } from '../router';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { NamePicker } from '../ui/NamePicker';
import { ProblemNotice } from '../ui/ProblemNotice';
import { changedMeanwhile, ifMatch } from '../ui/version';

// The policies of a user (PLAN Goals V and AA). A user holds policies of
// their own, beside those of their roles and groups: every one they get is
// shown with where it comes from, and their own are picked from the list
// and kept by the node on the user (ADR-0037). The console decides nothing
// of what the policies allow.

async function loadRolesAndGroups(signal: AbortSignal) {
  const [roles, groups] = await Promise.all([unwrap(api.GET('/roles', { signal })), unwrap(api.GET('/groups', { signal }))]);
  return { roles, groups };
}

/** Where a policy a user gets comes from, in words. */
interface Source {
  policy: string;
  via: string;
}

interface UserPoliciesProps {
  user: User;
  /** Called when the user was changed, or changed by somebody else meanwhile: read them again. */
  onChanged: () => void;
}

/** The policies a user gets, and the policies of their own. */
export function UserPolicies({ user, onChanged }: UserPoliciesProps) {
  const lists = useLoad(loadRolesAndGroups);
  const action = useAction();
  const own = user.policies ?? [];
  const [chosen, setChosen] = useState<string[]>(own);
  const same = chosen.length === own.length && chosen.every((name) => own.includes(name));

  if (lists.loading && lists.data === undefined) {
    return <Loading />;
  }
  if (lists.data === undefined) {
    return <ProblemNotice error={lists.error} />;
  }

  const rolesByName = new Map(lists.data.roles.map((item) => [item.name, item]));
  const sources: Source[] = own.map((policy) => ({ policy, via: 'their own' }));
  for (const name of user.roles) {
    for (const policy of rolesByName.get(name)?.policies ?? []) {
      sources.push({ policy, via: `role ${name}` });
    }
  }
  for (const groupName of user.groups) {
    const group = lists.data.groups.find((item) => item.name === groupName);
    for (const name of group?.roles ?? []) {
      for (const policy of rolesByName.get(name)?.policies ?? []) {
        sources.push({ policy, via: `group ${groupName} (role ${name})` });
      }
    }
  }

  const save = () => {
    void action.run(async () => {
      try {
        // Made from the user as this screen read them: the rest of the user
        // is sent as it was read, and the node refuses the change if they
        // were changed since (PLAN Goal AA).
        await unwrap(
          api.PUT('/users/{name}', {
            params: { path: { name: user.name }, header: ifMatch(user.version) },
            body: { roles: user.roles, groups: user.groups, disabled: user.disabled, policies: chosen },
          }),
        );
      } catch (error) {
        if (changedMeanwhile(error)) {
          onChanged();
        }
        throw error;
      }
      onChanged();
    });
  };

  return (
    <div className="user-policies">
      <h3 className="h6">Policies they get</h3>
      {sources.length === 0 ? (
        <p className="form-hint">None: this user is given no policy, so they may do nothing.</p>
      ) : (
        <ul>
          {sources.map((source) => (
            <li key={`${source.policy} ${source.via}`}>
              <a href={routeHref(['policies'])}>{source.policy}</a> <span className="form-hint">- {source.via}</span>
            </li>
          ))}
        </ul>
      )}
      <h3 className="h6">Policies of their own</h3>
      <NamePicker label="Policies of their own" kind="policies" selected={chosen} onChange={setChosen} disabled={action.busy} />
      <ProblemNotice error={action.error} />
      <button type="button" className="btn btn-outline-primary" disabled={action.busy || same} onClick={save} title="Save the policies of their own">
        <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save policies</span>
      </button>
      <p className="form-hint">
        Policies can also be given through a role, or a group that has one. Roles are made on the{' '}
        <a href={routeHref(['roles'])}>Roles</a> screen.
      </p>
    </div>
  );
}
