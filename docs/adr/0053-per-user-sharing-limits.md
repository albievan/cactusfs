# ADR-0053: Who may send by email, who sees every share, and per-user sharing limits (entry schema 17)

- **Status:** accepted (2026-12-21, PLAN AY.13; proposed the same day, PLAN AY.4).
- **Deciders:** Albie (open questions 107 to 113 of the threat model, answered 2026-12-21),
  Claude (the design).
- **Builds on:** ADR-0051 (sending a file by email, entry schema 16), ADR-0046 (the
  per-user upload limit and its level gate: the precedent), ADR-0006 (the single
  authorizer), ADR-0017 (the sources of policy).

## Context

ADR-0051 left seven questions open with defaults. Albie answered them on 2026-12-21:

- **Q107 (who may send):** "any one who has read or write access to the object or
  buckets". Asked whether write access alone should do, he chose: read access is needed.
- **Q108 (who sees every share):** "supers and admin users see all, other users will only
  see what they've sent". Asked which roles, he chose cluster-admin, bucket-admin and
  auditor.
- **Q109 (retention):** "keep 120 days but audit log will be kept forever with all the
  details".
- **Q110 (OIDC users):** accepted for now: they cannot send until a step-up exists.
- **Q111 (compression):** keep Deflate at level 9.
- **Q112 (size limit):** "i want to be able to set it ... per user and a global setting as
  the default, i.e. if not set at user level then use the global settings".
- **Q113 (shares a day):** 20 a day is enough, settable per user with a global setting,
  the global value used when a user has none.

He approved metadata level 17, a one-way upgrade, with the metadata copied before the
deploy.

## Decision

1. **Whoever may read a version may send it (Q107).** In `iam.Decide`, when no policy
   speaks of `s3:ShareByEmail`, the request is answered as `s3:GetObjectVersion` on the
   same object would be, and its source is the source that lets the caller read.
   - "Speaks of" means: an Allow statement that could apply to the caller - in their
     own policies, the bucket's statements about them, or a sub-bucket's policy that
     covers the object - has an Action pattern covering `s3:ShareByEmail` (`s3:*`
     included), whatever its Resource or Condition. Such a grant decides alone, so a
     grant fenced to some buckets or to a network stays fenced; reading does not widen
     it.
   - A Deny of `s3:ShareByEmail` in any source still refuses, so sending out of the
     organisation can be taken away from whom it should not be.
   - An API key's own policy is weighed the same way: with no Allow covering sending, it
     allows sending when it allows reading the version.
   - Write access alone gives nothing: the package is read as the sender.
   - Pattern analysis (`AnalysePolicy`) still reports what a pattern names. The rule is
     Decide's, as ownership is (ADR-0028).
   - The use case still asks both `s3:ShareByEmail` and `s3:GetObjectVersion`, at the code
     request, at the send and again at the claim.
2. **The administrators and the auditor see every share (Q108).** `bucket-admin` gains
   `admin:ListEmailShares` and `admin:GetEmailShare`. `cluster-admin` and `auditor` held
   them already. Revoking another user's share stays `cluster-admin`'s
   (`admin:RevokeEmailShare`). Everyone else sees, reads and revokes only what they sent.
3. **Records are kept 120 days by default (Q109).** The audit trail keeps every step for
   ever, recipients' addresses included, as before.
   - The schema-16 default of 90 days stays frozen where the state machine reads it:
     `applyPurgeShares` reads the settings at apply time. Changing that constant would
     make nodes of two releases, and a replay of old purges, decide differently.
   - Instead, once the cluster is at level 17, the leader's share sweeper stores the
     settings once, the new defaults with 120 days, when none are stored. That is one
     audited `PutSharingSettings` through Raft. Settings an administrator stored are
     never overwritten.
4. **Per-user limits (Q112, Q113).**
   - `iam.User` gains `MaxShareBytes` (1 B to 64 GiB) and `MaxSharesPerDay` (1 to 1000):
     the bounds of the global settings, defined in `iam` and aliased by `share`. 0 means
     none: the global setting applies.
   - A user's value may be above or below the global one, as the upload limit may
     (ADR-0046).
   - The API: `max_share_bytes` and `max_shares_per_day` on `User`, `UserCreate` and
     `UserUpdate`. On an update, 0 clears a value and an absent field keeps it.
     `EmailSharingAvailability` gives the caller's effective values.
   - Setting them is `admin:CreateUser` / `admin:UpdateUser`, as before. No new action.
5. **One resolver.** `share.Settings.ForUser(bytes, perDay)` gives, field by field, the
   user's value where it is set and the global one otherwise.
   - The use case applies it to the size, at the code request and at the send.
   - The state machine applies it to the day's count in `applyCreateShare`, from the
     sender's stored record, only when that record's `CreatedAt` is the share's
     `SenderUserCreatedAt`. A user made again under the name inherits nothing.
6. **Entry schema 17, metadata level 17.**
   - A user record carries the two fields only when set (`omitempty`). A user without
     them encodes byte for byte as before, and its `Version()` (If-Match) is unchanged.
   - Putting or replacing a user with either field is refused below level 17 (503
     `BelowLevel`). The entry that carries one is of schema 17, and a node of an older
     release stops at it rather than apply it differently.
   - Once every member runs 0.16.0 the level is 17, and the first entry written after
     that - an upload, or the sweeper storing the defaults - marks the state 17. From
     then on 0.15.0 cannot open it: there is no rollback, so the metadata is copied
     before the upgrade.
   - Pinned by `testdata/schema17.golden.txt`. The goldens of schemas 7 to 16 are
     unchanged.

## Consequences

- Every user who may read an object may now send it out by email: read-write and
  read-only users included, and custom policies that allow reading. Anyone who should not
  needs a Deny of `s3:ShareByEmail`. The mailed code, the password and the daily limit
  still bound it.
- A bucket-admin sees recipients' addresses and the addresses downloads came from: more
  people read that personal data.
- A per-user value above the global one lets that user send more, and larger, files. The
  daily limit is still counted in the replicated state, so no node can be used to get
  around it.
- A limit lowered after a code was issued holds at the send.
- Upgrading needs every node on 0.16.0 before a limit can be stored. The rolling upgrade
  from 0.15.0 is tested (`TestRollingUpgradeFromSchema16ToSchema17`).

## Alternatives considered

- **Granting `s3:ShareByEmail` to the read-only and read-write roles only.** Simpler, but
  a reader by a custom policy or by a bucket's policy could not send, which is not what
  Albie asked.
- **Capping a user's value at the global one.** Stricter, but then the global setting
  could not be the default for most users while one user sends more.
- **Changing the default retention in place.** It breaks the determinism of the
  replicated purge (Decision 3).
