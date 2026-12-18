# ADR-0047: The last sign-in, and sub-buckets without a depth limit (entry schema 14)

- **Status:** proposed (2026-12-18, PLAN AP.0), before any code of entry schema 14.
- **Deciders:** Albie (the goal, PLAN Goal AP), Claude (the design). Four choices are the
  planner's recommended defaults, in force until Albie confirms them (threat-model open
  questions 88 to 91): the shape of "no limit" in the contract, unlocking not counted as a
  sign-in, transformation targets kept at 14 levels, and explicit depths kept at 1 to 15.
- **Builds on:** ADR-0005 (rolling upgrades of the entry schema), ADR-0006 (the single
  authorizer, the audit trail), ADR-0017 (sub-buckets), ADR-0039 (nested sub-buckets, their
  depth a setting), ADR-0043 (sub-buckets without a count), ADR-0046 (entry schema 13).
- **Amends:** ADR-0039 items 1, 4, 6 and 8 and its Consequences: the bound of 15 levels
  becomes, when the setting is 0, a bound of 959 bytes of path, and the authorizer reads
  the unknown part of a chain in one read.

## Context

Albie (2026-12-18): "when i browse to Users all i want to see is a list of users and then a
add new user button [...] i also want to see the max upload size for each of the users and
when was the last date and time they logged in. then i want to see a list of all the API
keys in another tab. on the sub0-bukket settings page [...] when i spesify 0 as the max
levels it should have no limit on the levels."

- **Depth.** `bucket.MaxSubBucketDepth` (15) is both the default and the cap of the setting
  of ADR-0039, and part of the replicated format: the state machine of every member refuses
  a path of more than 15 segments (`checkSubBucketName`, `nestable`). "0 = no limit" means
  something only if sub-buckets can go deeper, which only a new entry schema can say.
- **The chain.** The authorizer reads each level of a key's chain separately, and each
  read is a consistency barrier (ADR-0039 item 6). At 15 levels that is at most 29 reads;
  past 15 it would grow with the depth.
- **Sign-ins.** Sessions are deleted on expiry, so nothing in the state says when a user
  last signed in; the audit trail does, but reading it per user has no bound.
- **Keys.** The admin API lists the keys of one user (`GET /users/{name}/keys`); the store
  already lists every key when the owner is empty.

## Decision

1. **The setting.** `max_depth` 0 means no deployment limit; explicit values stay 1 to 15
   (open question 91). The contract stays non-breaking: `PUT /settings/sub-buckets` takes
   `SubBucketSettingsPut` (`max_depth` 0..15), and `GET`/`PUT` answer `SubBucketSettings`
   with `max_depth` 1..15 plus `unlimited` - true when 0 was set, `max_depth` then reading
   15, the deepest a client of 0.11 knows (open question 88). A response minimum lowered
   to 0 is a breaking change of `/api/v1` for `oasdiff`.
2. **The structural bound.** With no limit a path is at most 959 bytes
   (`bucket.MaxSubBucketPathBytes`, 15 x 63 + 14, which keeps ADR-0039's 64 bytes of S3's
   1024-byte key for object names), so at most 480 levels
   (`bucket.MaxUnlimitedSubBucketDepth`), and a parent of a page at most 957 bytes
   (`MaxSubBucketParentBytes`). `bucket.ValidateDeepSubBucketPath` judges such a path: a
   bad segment is `ErrInvalidArgument`, over the bound `ErrSubBucketTooDeep`.
   `ValidateSubBucketPath` and `SubBucketSettings.Validate` are unchanged: they are the
   rule of schemas 12 and 13.
3. **What stays.** Lowering the setting refuses only new creates; deeper sub-buckets stay
   and a re-put keeps its place (ADR-0039 item 4). There is still no count (ADR-0043).
4. **The chain.** `bucket.SubBucketChain` follows a key up to 959 bytes of path. The
   authorizer reads the levels its request scope does not know in one consistent read,
   `ports.BucketAccessReader.GetSubBucketChainAccess`: the bucket's policy and every
   registered level from the first unknown one down to the first that is missing, each
   learnt at one read number. `sameChain`, the stale-absence re-read and `lookupFor` keep
   their meaning (ADR-0039 item 6). A Deny at any depth holds.
5. **Policies.** `iam.ParseSubBucketPolicy` confines a sub-bucket's policy by the same
   959 bytes, not 15 segments.
6. **Transformation targets** stay 1 to 14 levels: their document is replicated
   (`bucket.config.put`), and deeper targets would need a document version 3 (open
   question 90).
7. **The last sign-in.** A successful `SessionService.SignIn` - the one call that opens a
   new session - proposes its `session.put` with `signed_in_at`. Applying it writes
   `usersignins/<name>` in the same transaction as the session and its audit record. A
   newer time is never overwritten by an older one; the record is deleted with the user;
   a time older than the user's `created_at` is ignored when read; it is not part of
   `iam.User.Version()`, so an admin's If-Match edit is not refused because of it. Failed
   sign-ins, unlocking a locked session (open question 89), upload leases and
   password-change marks record nothing. `IAMStore.GetUser` and `ListUsers` fill
   `iam.User.LastSignInAt` in the same read; the API answers `last_sign_in_at`, absent
   when none is recorded.
8. **`GET /keys`** (`listAllAPIKeys`) lists every key with its owner and never its secret.
   It is decided once, as `admin:ListAPIKeys` on `arn:cactusfs:admin:::user` - the users
   as a whole - with no filtering per owner: a grant on `user/alice` alone is refused and
   the refusal audited. `cluster-admin` (`admin:*`) and `auditor` (`admin:List*`) hold it.
   The list is not paged, as `GET /users` is not.
9. **Entry schema 14.** `entrySchema14`, `stateSchema14`, `MetadataVersion = 14`
   (`internal/adapters/raftmeta/schema14.go`).
   - `ofSchema14`: a settings entry with `max_depth` 0, a `subbucket.put` deeper than 15
     levels, a `session.put` with `signed_in_at`. `versionOf` checks it first.
   - `decodeEntry` stops at `signed_in_at` in an entry below 14 (a release of 13 would
     drop it and its replica would part). Settings of 0 and a path deeper than 15 in an
     entry below 14 are refused where they are applied, as the release of 13 refuses
     them.
   - Below level 14 (`belowLevel14`): `PUT` of 0 is 503 with the level's words; a create
     deeper than 15 is 400 `SubBucketTooDeep`, as in 0.11.0, refused before anything is
     proposed; a sign-in records no time (`PutSignIn` is then `PutSession`).
   - As at 11 to 13, a put, a completion and a `subbucket.put` are written as 14 once
     every member knows it (`writtenAt`, the leader's raise); the first entry of 14 makes
     the state schema 14 (`raiseStateSchema`), which the release of 13 does not open: the
     change is one-way. The level floor of a state of 14 is 14.
   - The entries and records are pinned (`testdata/schema14.golden.txt`); the goldens of
     7 to 13 do not change.

   **Operator note.** Take a copy of the metadata before upgrading the last member if a
   way back may be needed.

## Consequences

- Authorizing a key in a chain the scope has not read is one read, whatever its depth;
  the deepest key may still need up to 480 policy parses, bounded by the parse cache
  (open question 92).
- Deep keys leave 64 bytes of a key for object names.
- Sign-ins before 0.12.0 are unknown; the console says "not recorded".
- The keys list is unpaged.
- The last sign-in is a convenience, not evidence: the audit trail stays the record.

## Alternatives considered

- **`max_depth: 0` in responses**: breaks the contract gate (`oasdiff` ERR); needs
  `/api/v2`.
- **Explicit values 1 to 480**: widens a response maximum, also breaking.
- **Reading the chain a level at a time** past 15: up to 480 barriers per request, a lever
  for whoever may create sub-buckets.
- **A batched touch command** for sign-ins, as for keys: loses atomicity with the session
  and buys nothing for rare sign-ins.
- **The time on the user record**: every sign-in would change `User.Version()` and fail
  an admin's If-Match edit with 412.
- **Filling in from the audit trail** on entry into 14: an unbounded scan inside one
  apply.
- **Filtering `GET /keys` per owner**: a grant on one user would reveal a partial list;
  the stricter reading is one decision on the users as a whole.
- **Deeper transformation targets**: a document version 3 and more of schema 14; a later
  goal if Albie wants it.
