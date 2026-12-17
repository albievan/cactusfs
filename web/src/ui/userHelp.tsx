import { routeHref } from '../router';

// What the user forms say under their fields (PLAN AN.1): the same words on
// the form that makes a user and on the one that changes one.

/** What is said under the roles of a user. */
export const ROLES_HELP = 'What the user may do. Built-in roles come with CactusFS.';

/** What is said under the groups of a user. */
export const GROUPS_HELP = 'The user also gets the roles of every group they are in.';

/** What the groups picker says when there are no groups at all, with where to make one. */
export function NoGroups() {
  return (
    <>
      No groups yet. <a href={routeHref(['groups'])}>Create a group</a> to give several users the same roles.
    </>
  );
}
