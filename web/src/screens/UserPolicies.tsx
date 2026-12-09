import { api, unwrap, type User } from '../api/client';
import { routeHref } from '../router';
import { useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';

// The policies of a user (PLAN Goal V). A user holds policies only through
// roles and groups: what they get is shown, with where each comes from. To
// give a user policies, give them a role that holds them - picked from the
// list above, or made on the Roles screen. The console makes no role of its
// own for a user: which role belongs to whom is not the console's to decide
// (ADR-0032), and a role it named for a user could be held by others too.

async function loadRolesAndGroups(signal: AbortSignal) {
  const [roles, groups] = await Promise.all([unwrap(api.GET('/roles', { signal })), unwrap(api.GET('/groups', { signal }))]);
  return { roles, groups };
}

/** Where a policy a user gets comes from, in words. */
interface Source {
  policy: string;
  via: string;
}

/** The policies a user gets, and where each comes from. */
export function UserPolicies({ user }: { user: User }) {
  const lists = useLoad(loadRolesAndGroups);

  if (lists.loading && lists.data === undefined) {
    return <Loading />;
  }
  if (lists.data === undefined) {
    return <ProblemNotice error={lists.error} />;
  }

  const rolesByName = new Map(lists.data.roles.map((item) => [item.name, item]));
  const sources: Source[] = [];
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
      <p className="form-hint">
        To give {user.name} policies, give them a role that holds those policies, or put them in a group that has
        one. Roles are made on the <a href={routeHref(['roles'])}>Roles</a> screen.
      </p>
    </div>
  );
}
