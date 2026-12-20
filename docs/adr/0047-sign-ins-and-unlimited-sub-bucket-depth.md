# ADR-0047: The last sign-in, and sub-buckets without a depth limit (entry schema 14)

- **Status:** accepted (2026-12-18, PLAN AP.11); proposed in AP.0 before any code of entry
  schema 14, implemented by PLAN AP.1 to AP.8 and AP.13, and item 10 by Goal AQ (AQ.1,
  AQ.2). Each decision below says what was built where it differs from the proposal.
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
  Item 10 amends ADR-0045: sub-buckets before and after the item, a transformations
  document of version 3.
- **Amended by:** ADR-0049 (proposed 2026-12-18, accepted 2026-12-20, PLAN AS.13; PLAN Goal AS): item 10.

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

   **As built.** When the scope does not know the chain's first level,
   `Authorizer.scopedPolicy` reads the whole chain with the bucket's policy in that one
   read (`requestScope.learnChain`), so a cold chain is one read - not the policy with
   level 1, then the rest, then level 1 again. `sameChain` re-reads the levels read
   before the newest in one chain read from the first of them. `readChainAccess`
   refuses an answer of other paths than were asked (`ErrIntegrity`) and forgets the
   parsed policy of a level found gone or without one. The raftmeta store decodes the
   bucket's record once and opens its sub-buckets once a read, then one Get and one
   decode a level (review of AP.4 to AP.6: the record had been decoded once a level).
   `TransformService` no longer finds every target too deep when the setting is 0.
5. **Policies.** `iam.ParseSubBucketPolicy` confines a sub-bucket's policy by the same
   959 bytes, not 15 segments.
6. **Transformation targets** stay 1 to 14 levels: their document is replicated
   (`bucket.config.put`), and deeper targets would need a document version 3 (open
   question 90). Version 3 came with item 10, for sub-buckets around the item; the
   target sub-bucket itself still stays 1 to 14 levels.
7. **The last sign-in.** A successful `SessionService.SignIn` - the one call that opens a
   new session - proposes its `session.put` with `signed_in_at`. Applying it writes
   `usersignins/<name>` in the same transaction as the session and its audit record.
   `signed_in_at` is the proposing gateway's clock, so applying it (`applyIAM`) caps it
   at the leader's time of the entry: the time kept is `min(signed_in_at, entry time)`.
   The entry time never goes back, so a gateway whose clock runs ahead cannot store a
   sign-in in the future, which no later sign-in would then move (the rule below). Every
   node applies the same entry with the same entry time, so the cap is deterministic; an
   entry without a time (none is written at schema 14) keeps the time it says. A
   newer time is never overwritten by an older one; the record is deleted with the user;
   a time older than the user's `created_at` is ignored when read; it is not part of
   `iam.User.Version()`, so an admin's If-Match edit is not refused because of it. Failed
   sign-ins, unlocking a locked session (open question 89), upload leases and
   password-change marks record nothing. **As built:** `PutSignIn` does not read the
   level itself; the entry is held to the level where every attempt of `propose` writes
   it (`heldTo` drops `signed_in_at` below 14), so a leader that refuses schema 14 gets
   the session alone and the sign-in still succeeds. `IAMStore.GetUser` and `ListUsers` fill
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
   - **The level's words reach the caller** (review of Goal AQ). Every refusal below a
     level - `belowLevel12`, `belowLevel13`, `belowLevel14` and the `porttest` fake - is a
     `ports.BelowLevelError{At, Needs, What}` (`internal/ports/levels.go`), which wraps
     `domain.ErrUnavailable` with the same error text as before; the management API puts
     its `Detail()` - "the cluster is at metadata level 13, sub-buckets without a depth
     limit from 14" - in the 503's problem `detail`, so that the console tells a refusal
     for the level from any other 503. The levels are no secret (`GET /settings` says
     the cluster's); every other 503 keeps no detail.
   - As at 11 to 13, a put, a completion and a `subbucket.put` are written as 14 once
     every member knows it (`writtenAt`, the leader's raise); the first entry of 14 makes
     the state schema 14 (`raiseStateSchema`), which the release of 13 does not open: the
     change is one-way. The level floor of a state of 14 is 14.
   - The entries and records are pinned (`testdata/schema14.golden.txt`); the goldens of
     7 to 13 do not change.

   **Operator note.** Take a copy of the metadata before upgrading the last member if a
   way back may be needed.
10. **Sub-buckets around a transformation's item** (PLAN Goal AQ, Albie 2026-12-18: "if the
    user selected a target bucket and a sub-bucket the user can still add additional
    sub-bucket [...] `<bucket>/<sub-buckets>/<prefix bucket>/<item>/<suffix
    sub-buckets>/<GUID.ext>` if the prefix or suffix is empty then ignore"). Added to
    entry schema 14 before it was released, so no schema 15 is needed.
    - `bucket.TransformRule` gains `TargetPrefix` (`target_prefix`) and `TargetSuffix`
      (`target_suffix`), both omitted when empty; each is one or more sub-bucket names
      joined by `/`. A copy goes to `[p/][q/]<item>[/s]/<uuid>[.<ext>]`
      (`TargetSubBucketPath`, `TargetKey`); the UUID is unchanged (ADR-0044 item 3). With
      neither, the key, the path and the document are those of before, byte for byte.
    - **The bound is bytes, not levels.** `TargetSubBucket` alone keeps its rule of 1 to
      14 segments (item 6; a version-2 document is judged as before). With a prefix or
      suffix, the deepest path `[p/][q/]<item>[/s]` - with an item of the pattern's own
      length, which every item has - is at most `MaxSubBucketPathBytes` (959), the
      structural bound of item 2, which keeps every copy's key within S3's 1024 bytes
      (959 + 1 + 36 + 1 + 16 = 1013, as ADR-0045 item 2). How many levels that is, is the
      deployment's setting to judge, where it is judged already: `TransformService.Put`
      refuses with `ErrSubBucketTooDeep` (400) when the deepest level of the rules into a
      target is deeper than `max_depth`, and with no limit only the bytes apply. A cap of
      14 levels before the item was rejected: it is a second rule beside the setting
      that already decides depth, and it would still let the suffix go deeper, so it
      would not bound anything the setting does not.
    - **What is made.** `TransformRule.TargetSubBuckets(item)` lists every level of the
      prefix, the item and every level of the suffix, outermost first, below the target
      sub-bucket. The executor (`TransformExecutor.subBuckets`) looks up the deepest
      first and uses it when there (one read, as before); otherwise it looks up the
      target sub-bucket (gone: `no_target_sub_bucket`, never made - ADR-0045 item 6),
      then each level outermost first down to the first missing one, and creates that
      one and every one below it through `SubBucketService.Create` as the owner. A level
      deeper than the setting now is `sub_bucket_too_deep`; the levels above it, made
      by then, stay and are reused by the next copy (the residual of ADR-0045, one or
      more levels). `Put` checks none of the levels: they need not be there.
    - **Document version 3.** A transformations document with a rule that has a prefix or
      a suffix is `TransformationsVersion3`; without one it stays version 1 or 2, byte for
      byte. A release of schema 13 does not read version 3 (`ErrUnsupportedFormat`, a
      refusal where it is applied), so the entry is of schema 14 (`ofSchema14`): the store
      refuses it below level 14 before proposing (`belowLevel14`, 503 "... sub-buckets
      around a transformation's item from 14"), and `checkTransformations` refuses it in
      an entry or a state below 14 on every member alike, as it refuses version 2 below
      12. The golden of schema 14 gains the entry and the stored document; it was
      written again by its writer and its frozen SHA-256 moved once, inside the
      unreleased schema.
    - **Contract.** `TransformRule.target_prefix` and `target_suffix` (optional, the
      pattern of a sub-bucket path or `""` - `^(...)?$` - maxLength 957) and the same two
      on `TransformTest`, whose `target_key` has them around the item; non-breaking for
      `oasdiff`. An empty string sent is taken as left out (Albie's "if the prefix or
      suffix is empty then ignore"), unlike `target_sub_bucket`, whose empty string stays
      a 400.
    - **Console** (AQ.2). "Sub-buckets before the item" and "Sub-buckets after the item"
      below the target tree, each checked as typed as a path and left out when empty;
      the 959 bytes are a hint, never a check - the API decides, as it decides the depth.
      A 503 naming the level says every node must run 0.12.0; a 200 from a node of 0.11.0
      that dropped them is said.
    - No new event, port, flag or skip reason.

11. **The contract and the console, as built.** `SubBucketParentValue` was widened to
    `(/seg)*`, maxLength 957, together with the console's `SUB_BUCKET_PARENT_PATTERN`
    (AP.8; left unwidened in AP.1 so that the console's test held). The console's
    routes are `#/users` (the list, with "Add user"), `#/users?new` (the form) and
    `#/users?tab=keys` (every key): queries, so that the user names `new` and `keys`
    keep their pages. "Last sign-in" says "Not recorded (recorded from 0.12.0)" when
    there is none; the keys tab says on a 404 that every node must run 0.12.0. The
    console also offers a level's folders - key prefixes that are not registered - to be
    made sub-buckets with the create call, in the Sub-buckets sections and in a
    transformation's target tree (PLAN AP.13); the server decides as for any creation,
    and a rule's target is still a registered sub-bucket (ADR-0045).

## Consequences

- Authorizing a key in a chain the scope has not read is one read, whatever its depth;
  the deepest key may still need up to 480 policy parses, bounded by the parse cache
  (open question 92). Measured worst case of that one read (2026-12-18, Apple M3, one
  node): a bucket policy and 480 sub-bucket policies of 20 KiB each are read in 17.6 to
  22.9 ms with 10.6 MB allocated (`BenchmarkGetSubBucketChainAccessAt480`; 34 to 42 ms
  and 30.7 MB before the review fix), almost all of it the JSON decode of the 481
  policies; the parses come on top when the cache does not hold them. A whole decision
  at 480 levels with small policies on the in-memory store takes 5.3 to 5.9 ms
  (`BenchmarkAuthorizeAtDepth480`). Only another record format would lower the decode.
- Schema 14 is one-way for every cluster that reaches level 14 (`writtenAt`), whether or
  not a depth of 0, a sign-in or a version-3 document was ever written: the first
  ordinary write after the last member registers makes the state 14.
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
- **Deeper transformation targets**: more of schema 14; a later goal if Albie wants it.
  Goal AQ reaches deeper through the levels around the item instead (item 10), and
  `target_sub_bucket` stays 1 to 14 segments.

## Amended by ADR-0049 (accepted 2026-12-20)

ADR-0049 (PLAN Goal AS), accepted, amends item 10: a target template covers a target
prefix and suffix (the legacy layout is the template
`[<prefix>/]{item}[/<suffix>]/{uuid}.{ext}`, proven equal by a property test), so a rule
has one or the other, never both. A rule with a template is a transformations document of
version 4, at entry schema 15; a rule with a prefix or suffix stays of version 3.
