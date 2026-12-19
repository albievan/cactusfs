# ADR-0039: Nested sub-buckets, their depth a setting (entry schema 12)

- **Status:** accepted (2026-12-15, PLAN AK.9); proposed the same day (PLAN AK.0), before
  any code of entry schema 12. The goal is Albie's (PLAN Goal AC, 2026-12-12), which was
  his approval of the schema change (then numbered 9; renumbered 11 on 2026-12-14 and 12
  the same day by ADR-0043 item 7). Folded with Goal AK into one release at entry schema
  12 (ADR-0045). Implemented by PLAN AC.1 to AC.7 (with AK.3 for the schema): the domain
  (`bucket.ValidateSubBucketPath`, `SubBucketSettings`, the two actions), the contract,
  the ports, entry schema 12 (`internal/adapters/raftmeta/schema12.go`), the authorizer's
  chain and `app.SubBucketSettingsService`, the handlers and the console (Settings >
  Sub-buckets, nested sub-buckets in a sub-bucket's details). What was decided while it
  was built is written in below. Amends ADR-0017 ("sub-buckets do not nest"), ADR-0038
  (a sub-bucket follows its bucket, now down a chain) and ADR-0043 (no count at any
  depth; `listSubBucketPages` gains `parent`).
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0005 (rolling upgrades of the entry schema), ADR-0006 (the single
  authorizer), ADR-0017, ADR-0038, ADR-0043.

## Context

Albie: "yes, create a new goal and the max sub-bucket level must be defined under the
settings menu and the default must be 15. make sure to add this to the policy." Whoever
has access to bucket `xyz` can make `xyz/level1`, then `xyz/level1/level2`, and so on.

ADR-0017 made a sub-bucket a named first-level prefix of its bucket: "no slash,
sub-buckets do not nest". The name is part of the replicated format -
`bucket.ValidateSubBucketName` is applied by the state machine of every member - so a
name with a slash can only be accepted by a new entry schema, refused until every member
applies it (ADR-0005). ADR-0043 lifted the count of sub-buckets at schema 11 and kept the
number 0039 for this change, now at schema 12.

## Decision

1. **A sub-bucket is a path.** Its name is 1 to `bucket.MaxSubBucketDepth` (15)
   segments joined by `/`, each of which follows ADR-0017's rule (1 to 63 lower-case
   letters, digits and hyphens, beginning and ending with a letter or digit):
   `bucket.ValidateSubBucketPath(path, maxDepth)`. 15 segments of 63 bytes and their 15
   slashes leave 64 bytes of S3's 1024-byte key. `ValidateSubBucketName` is unchanged and
   names one segment. `Parent("a/b/c") = "a/b"`, `Depth("a/b/c") = 3`, and
   `SubBucketChain(key)` names every path a key or a listing's prefix is in, outermost
   first. The keys of `a/b` are those that begin `a/b/`: they are keys of `a` as well.
   No path is derived from a name: a sub-bucket is still a range of keys.
2. **No count at any depth** (ADR-0043): no limit per parent and none per bucket. The
   "10 per parent, 100 per bucket" of the first plan is withdrawn.
3. **A child needs its parent; a parent with children is not deleted.** Creating `a/b`
   when `a` is not registered is `ErrNoSuchParentSubBucket` (404 `NoSuchParentSubBucket`);
   deleting `a` while `a/b` exists is `ErrSubBucketNotEmpty` (409 `SubBucketNotEmpty`,
   which also covers children). Both are decided where the entry is applied, as the
   emptiness of a sub-bucket is (ADR-0017), so every replica decides alike: a creation
   is judged by the depth of the settings first and by its parent after (`nestable`),
   and a delete is refused while a child exists whatever the schema of its entry (a
   state below 12 holds no path, so the release of schema 11 decides alike).
4. **The depth is a deployment setting**, replicated: `SubBucketSettings{MaxDepth}`, 1 to
   15, default 15 while none is set (`bucket.DefaultSubBucketDepth`). It is set by the
   command `subbucket.settings.put` and read through `ports.SubBucketSettingsStore`; it
   is shown and changed under Settings in the console (`GET`/`PUT
   /api/v1/settings/sub-buckets`, `Idempotency-Key`, CSRF as every settings change).
   A create deeper than the setting is `ErrSubBucketTooDeep` (400 `SubBucketTooDeep`),
   decided where the entry is applied against the setting in the replicated state at
   that point of the log - never a node's own copy. Lowering it refuses only new
   creates: what is there stays, because removing data is irreversible, and a
   sub-bucket put again keeps its place whatever the setting says. Below level 12 the
   setting is neither read nor changed (503): the store answers `ErrUnavailable` before
   it reads the state. The change is audited in the entry that makes it. No event is
   published for the setting (as mail settings).
5. **Policy.** "Add this to the policy" is read both ways (the stricter reading):
   - the actions `admin:GetSubBucketSettings` and `admin:PutSubBucketSettings` on
     `arn:cactusfs:admin:::sub-bucket-settings`, in the catalogue; `cluster-admin` holds
     both (`admin:*`), `auditor` reads (`admin:Get*`), no role of buckets or objects
     touches them;
   - a nested sub-bucket's policy is confined to its own keys:
     `arn:aws:s3:::<bucket>/<path>/*` (or the bucket, for listing), never its parent's.
6. **The chain decides.** A key is judged by the identity policies, the bucket's policy
   and the policy of **every registered sub-bucket on its chain**, outermost first, as one
   source: a Deny in any refuses, an Allow in any allows, the bound of an API key applies
   after (`iam.Request.SubBucketPolicy` and `SubBucketPolicies`). A Deny in `a` holds for
   every key of `a/b`; an Allow in `a/b` grants what `a` and the bucket are silent about.
   An anonymous caller is let in by none and refused by any Deny. A child follows its
   parent as a first-level sub-bucket follows its bucket (ADR-0038): who may list the keys
   of `a` sees the sub-buckets inside it. As built (`app.Authorizer.subBucketPolicies`):
   - **One level a read.** Each sub-bucket on the chain is read as ADR-0043 reads one
     (`GetSubBucketAccess`, with the bucket's policy in one consistent read), outermost
     first, stopping at the first that is not registered - a sub-bucket is made only
     inside one that is. Each read must find the bucket's policy the request scope
     decided by (SHA-256), else 503.
   - **One state (`sameChain`).** Levels one request scope read at different moments are
     decided together only once each read older than the newest has been read again and
     found the same - registered or not, and the same policy document - else 503
     (`ErrUnavailable`). They are then numbered as of the newest read, so the next request
     of the scope on the same chain reads nothing. A chain of n levels new to a request
     costs at most 2n-1 reads in the common case.
   - **A page decides only listings (`lookupFor`).** What a page of sub-buckets told the
     scope - that a path is registered, with its policy, or that a first-level name is in
     none when the page was the whole first level - answers only a listing
     (`s3:ListBucket`, `s3:ListBucketVersions`, `s3:ListBucketMultipartUploads`), the
     decisions those pages are read for. A read, a write or any other action is decided
     from the sub-buckets the scope read itself, so a stale page cannot allow it.
   - **A stale absence.** A level the scope knows to be absent while a path inside it is
     known registered is read again (one read more), and the request is refused with 503
     if it is still absent: the two are no one state.
   - The explanation of a decision cites the sub-bucket of each statement it names
     (`Citation.SubBucket`, `sub_bucket` in the API).
7. **Lists by parent.** `listSubBucketPages` gains an optional `parent` (a path, at most
   895 bytes): without it the first level, as today; with it the children of that
   sub-bucket. Summaries gain `path` and keep `name` as the last segment, because `name`
   is a response field with a pattern and widening it would break `oasdiff` and older
   clients. The deprecated `listSubBuckets` is left as it is (first level, first 10).
   `{name}` in a path of the management API is a percent-encoded path (`a%2Fb`).
8. **Entry schema 12.** `entrySchema12`, `MetadataVersion = 12`. `versionOf` is 12 for a
   `subbucket.put` whose name has a `/` and for `subbucket.settings.put`; below level 12
   (a member of an older release remains) neither is proposed and the caller is told
   `ErrUnavailable` (503), with nothing logged; a page with a `parent` is 503 too. In an
   entry below 12 a name is one segment, as the release of 11 has it. As at 11, once
   every member knows schema 12 a put, a completion and a `subbucket.put` are written
   as 12 (`writtenAt`), so the first ordinary write after the last member has registered
   makes the state schema 12, which the release of schema 11 refuses to open: the change
   is one-way. A state of 12 keeps the level floor at 12 while a new member has not
   registered. First-level creation is decided as in schema 11. Tag rules (ADR-0018)
   stay on first-level sub-buckets. The entries are pinned
   (`testdata/schema12.golden.txt`); the goldens of 8, 10 and 11 do not change. The rise
   is tested in process (`TestRollingUpgradeToSchema12`: no entry or state of 12 until
   the last member) and, with the binaries of `9db867e` (0.9.0, build 414), by PLAN AK.8.

   **Operator note.** As for schema 11: take a copy of the metadata before upgrading the
   last member if a way back may be needed.

## Consequences

- A key may be in up to 15 registered sub-buckets; authorizing it reads each on its
  chain, so the cost of a decision grows with the depth (at most 2n-1 reads for n levels,
  29 at the deepest, and one more for a stale absence), never with the number of
  sub-buckets. `MaxSubBucketDepth` bounds that cost whatever the setting; the domain
  judges a chain without allocating (`TestDecideAllocations`).
- Residual (ABA): a sub-bucket's or the bucket's policy changed and changed back between
  two reads of one request scope is not seen - `sameChain` compares documents, not
  versions - as it was not before nesting with the bucket's policy. Each level decided
  is a document that was committed and found the same at the newest read; what is missed
  is a state that held only between the two.
- A chain read may answer 503 under a burst of changes to the policies on it; the
  client retries.
- A deep sub-bucket leaves little of a key's 1024 bytes for the object's own name.
- Nothing bounds the number of sub-buckets (ADR-0043); depth adds no new bound on it.
- A depth lowered later leaves deeper sub-buckets that cannot be made again once removed.

## Alternatives considered

- **A count per parent and per bucket** (the first plan): withdrawn by Albie's answer of
  2026-12-14.
- **Widening `name` to a path** in the contract: a breaking change of a response pattern.
- **The depth decided by each gateway from its own setting**: two nodes could decide one
  create differently; the setting is read where the entry is applied.
- **Separate parents with a policy of their own each and no chain**: a Deny on `a` would
  not hold for `a/b`, which reads as a hole.

## Amended by ADR-0047

ADR-0047 (accepted 2026-12-18, PLAN AP.11) amends items 1, 4, 6 and 8 and the
Consequences at entry schema 14: a setting of 0 means no deployment limit, bounded only by
959 bytes of path (at most 480 levels); the authorizer reads the unknown part of a chain in
one consistent read. What is written above is unchanged as the rule of schemas 12 and 13.
