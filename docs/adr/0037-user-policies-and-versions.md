# ADR-0037: Policies of a user's own, and changes of users and groups at a version

- **Status:** accepted (2026-12-10, PLAN Goal AA).
- **Deciders:** Albie (the answers: "3. yes", "8. fix the issue"), Claude (the design).

## Context

Goal V's review took out a console feature that gave a user policies "directly" through a
role the console made and named `user.<name>`: which role belongs to whom was decided by
the console, and the node did not know it - a group or another user holding that role
would have been changed with it. Albie asked for direct grants made by the node.

Goal Q's review left open that the console changes a user or a group by reading it and
writing it back whole (`GET`, then `PUT /users/{name}`, `PUT /groups/{name}`): another
administrator's change between the two - a role taken away, a user disabled - is written
over. Albie asked for it to be fixed.

Both change what a user record holds and what an entry carries. Metadata schema 7 (Goal W,
ADR-0036) is not in a release yet - v0.7.0 is schema 5 - so both join it.

## Decision

1. **A user holds policies of their own** (`User.Policies`), beside those of their roles
   and groups, as an AWS IAM user holds attached policies. They are kept on the user's
   record; `PUT /users/{name}` with `policies` sets them (absent keeps them, an empty list
   takes them away) under `admin:PutUser`, the action that gives roles. The node resolves
   them with the others, each policy once; a policy that is not there is refused; a
   policy a user holds is in use and cannot be deleted. Bucket links (ADR-0035) and the
   explanation of access count them; the console picks them from the list.
2. **A user and a group carry a version** (`User.Version`, `Group.Version`): a hash, as
   netstrings, of everything a change could undo - groups, roles, policies, status,
   address and time of creation for a user; roles and time of creation for a group. The
   password hash is not part of it: the API never shows it, and the entry of an edit
   that names no password carries `keep_password`, so that the state machine keeps the
   hash stored when the entry is applied - a password changed after the edit read the
   user (a reset by email, say) is not written back. The API answers the version as
   `version` on every user and group. Since it decides in the state machine whether an
   entry changes anything, **the hash and the fields it covers are part of metadata
   schema 7**: every release must compute it the same way, it is pinned by a test of
   fixed values, and changing it is a new schema.
3. **A change at a version** (`If-Match` on `PUT /users/{name}` and `PUT /groups/{name}`,
   the version quoted or not) is made only while what is stored is still of that
   version. It is decided by the state machine, in the entry that makes the change
   (`if_match` in the IAM command), not by the use case before proposing it: of two
   changes made from one version, one is made and the other is refused with 412
   `PreconditionFailed`. Without `If-Match` a change is made as before.
4. **The console** sends the version it read with every change of a user or a group. A
   change that keeps what it does not touch - the enable/disable button of a row, a role
   given or taken by the composer - reads again and tries again, at most three times; an
   edit a person made in a form is not tried again: it is refused, said, and the user or
   group is read again.
5. **Schema 7** gains a user with policies and an IAM command with `if_match`: both are
   refused while a member of an older release remains, as every entry of schema 7 is,
   and an entry that claims an older schema and carries them is refused. The golden file
   pins their encoding; the encodings pinned before are unchanged.

## Consequences

- A user's access is no longer only roles and groups: whoever reads a user's rights reads
  their own policies too (the user's page lists them first, as "their own").
- A client that does not send `If-Match` behaves as before; the version is an addition.
- Roles and policies are still changed whole without a version; their editors are single
  documents, and the lost update there was not raised. The same mechanism can carry them.
- The create-only check of a sub-bucket (Goal U) stays a check before the change, as
  Albie decided on 2026-12-10.
- The commits of Goal W pushed on 2026-12-09 (024a8a5 to e1ba579) write schema 7 without
  `policies`, `if_match` or `keep_password`, and would apply such entries without them. No
  release carries them and no deployment runs them; no node of those commits may join a
  cluster of this build.
- Until every member runs this release, every change of a user or a group the console
  makes - now always with `If-Match`, an entry of schema 7 - is refused with 503, "the
  cluster is being upgraded", as every entry of schema 7 is.
