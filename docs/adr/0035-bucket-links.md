# ADR-0035: What is linked to a bucket, and its full resource names

- **Status:** accepted (2026-12-09, PLAN Goal T).
- **Deciders:** Albie (the goal), Claude (the design).

## Context

Albie: "when I look at a bucket's details I want to see all details, even policies, users
etc. linked to the bucket; I also want to see the full resource name". The bucket page
showed the bucket's own policy and its sub-buckets' policies, not who reaches the bucket
through identity policies, and it never named the bucket's ARN. Which Resource pattern
names which bucket is a question of the policy language - `arn:aws:s3:::city*` names
`citydeep`, `*/reports/*` some of its keys - and the console reckons no coverage of a
wildcard (ADR-0032).

## Decision

1. The node answers `GET /api/v1/buckets/{bucket}/links`: the bucket's ARN and its
   objects' ARN, the identity policies with a statement that names the bucket or keys of
   it and has an S3 action, per statement its Sid, effect, actions, the patterns that name
   it, whether it is conditional, whether it names the bucket, and whether it names none,
   some or all of its keys; the roles holding those policies, the groups holding those
   roles, and the users holding them directly or through a group.
2. Coverage is decided in the domain (`internal/domain/iam/links.go`): a pattern names the
   bucket when it matches its ARN as the authorizer matches (`wildcardMatch`); it names
   some keys when some string beginning `arn:aws:s3:::<bucket>/` matches it, and all keys
   when every such string does - decided by reading the prefix through the pattern's
   places and then every character the pattern names and one it does not. Both are
   property-tested against matching every string up to a length, and fuzzed.
3. A statement whose actions are all administrative is no link, whatever its resources.
4. The gate is `admin:ListPolicies`, which shows every policy document already: no new
   action. Roles, groups and users are included only where the caller is `Allowed`
   `admin:ListRoles`, `admin:ListGroups` and `admin:ListUsers` (not audited; flagged
   `*_included`). Whether the bucket is there is told only to who may know its name -
   `s3:ListAllMyBuckets`, or `s3:ListBucket` on it (ADR-0034) - and anybody else is refused
   through the gate whether it is there or not: the answer finds out no bucket name (added
   after the review). A bucket that is not there is then 404.
5. A link says a statement is about the bucket, not what it allows; "Who may do this?"
   answers that. An API key's inline policy is no link: it only narrows its owner.
6. The console shows both ARNs with copy buttons in the bucket's details, each
   sub-bucket's objects' ARN in its panel, and a folded "Linked to" section.

No Raft entry, on-disk or crypto change.
