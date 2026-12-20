# ADR-0045: A transformation into a sub-bucket of its target

- **Status:** accepted (2026-12-15, PLAN AK.9); proposed the same day (PLAN AK.0), before
  any code of entry schema 12. Amends ADR-0044. Released with ADR-0039 at entry schema 12
  (PLAN Goals AC and AK). Implemented by PLAN AK.1 to AK.6: the domain
  (`TransformRule.TargetSubBucket`, `TransformationsVersion2`), the contract, the state
  machine's check of version 2 (`checkTransformations`), `app.TransformService` and
  `app.TransformExecutor`, the handlers and the wiring, and the console's tree
  (`web/src/ui/SubBucketTree.tsx`). What was decided while it was built is written in
  below. Amended by ADR-0049 (proposed 2026-12-18, accepted 2026-12-20, PLAN AS.13; PLAN Goal AS): item 2.
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0006 (the single authorizer), ADR-0039 (nested sub-buckets, entry
  schema 12), ADR-0043 (sub-buckets without a limit, paged lists), ADR-0044 (name
  transformations).

## Context

Albie (2026-12-15): "when a user setup a transformation policy and selects a target
bucket then that target bucket might have sub-buckets, i want you to show all sub-bucket
for the target bucket and allow the user to select the sub-bucket as the target. display
the sub-buckets as a treeview [...] all collapsed and when the user select a sub-bucket in
the tree it's sub buckets must then be populated until there is no more sub-buckets."
Then: "use the bootstrap treeview without any objects only bucket and sub-bucket in the
transformation section".

Under ADR-0044 a copy goes to `<target>/<item>/<uuid>.<ext>` and `<item>` is made as a
first-level sub-bucket of the target. Copying into a chosen sub-bucket `p` puts the item
one level down: `<target>/<p>/<item>/...`, and `p/<item>` is a nested sub-bucket - which
only ADR-0039 allows.

## Decision

1. **A rule's target sub-bucket.** `TransformRule.TargetSubBucket` (JSON
   `target_sub_bucket`, omitted when empty) is a path of 1 to 14 segments
   (`bucket.ValidateSubBucketPath(p, MaxSubBucketDepth-1)`), so that the item below it is
   at most at depth 15. Empty means the bucket itself, as before.
2. **The target key** is `<p>/<item>/<uuid>.<ext>` (or without the extension); the UUID
   is unchanged (ADR-0044 item 3) - the path is a prefix only. A key is at most
   14 × 63 + 14 + 63 + 1 + 36 + 1 + 16 = 1013 bytes; a property test holds every valid
   rule's key under S3's 1024, instead of a check at run time.
3. **The item is made as the nested sub-bucket `p/<item>`** when missing, as the rules'
   owner, and reused when it is there (ADR-0044 item 8, one level down). As built
   (`TransformExecutor.subBucket`), after the checks of the source (its version, SSE-C,
   a copy's or a replica's lineage): `p/<item>` is looked up; when it is missing, `p` is
   looked up before anything is created - `p` gone is the skip `no_target_sub_bucket`
   (the target bucket gone, `no_target_bucket`) without a creation that would be refused,
   and audited, at every write; then `p/<item>` is created through
   `app.SubBucketService.Create` as the owner, without a policy, so it is authorized as
   any creation is (`s3:PutSubBucket`, or following `s3:PutObject` on `<p>/<item>/` with
   the chain judged, ADR-0038). One made meanwhile (`ErrSubBucketExists`) is used;
   `ErrNoSuchParentSubBucket` (`p` removed between the two reads) is
   `no_target_sub_bucket`, and `ErrSubBucketTooDeep` is `sub_bucket_too_deep`. The copy
   is written after, and is authorized on its own.
4. **Document version 2.** A transformations document with a rule that has a target
   sub-bucket is of version 2; one with none stays version 1, byte for byte, so the rules
   already stored and the schema-11 golden do not change. `ParseTransformations` reads 1
   and 2, and refuses a document whose version is not the one `Document` would write for
   its rules. The state machine parses the document (`checkTransformations`,
   `DisallowUnknownFields`): a member of schema 11 would refuse what a member of 12
   applies, and the replicas would diverge. So a version-2 document is proposed only at
   metadata level 12 (`ErrUnavailable`, 503, below it) and refused by the state machine
   in an entry or a state below 12 on every member alike.
5. **Saving, stricter reading.** Saving a rule with a target sub-bucket asks, in this
   order: `s3:PutObject` on `<target>/<p>/*` with the chain of sub-buckets judged
   (ADR-0039 item 6); then the bucket; then the sub-bucket `p`, which must exist
   (400 `InvalidArgument` "there is no target sub-bucket" - Put never creates it); then
   `Depth(p) + 1 <= MaxDepth` of the setting (400 `SubBucketTooDeep`). Authorization
   comes before existence, so who may not write learns nothing of what is there. Audit
   targets name `<bucket>/<p>`. The deployment's settings are read after the bucket and
   before the sub-bucket, so below level 12 such a rule is 503 whatever the path; the
   order of what the caller is told is unchanged. As built (`TransformService.Put`):
   `s3:PutBucketTransformation` on the source bucket first; then the owner and the rules
   in place; then, for each distinct target in order of bucket and path
   (`admitTarget`), `s3:PutObject` on `<target>/*` or `<target>/<p>/*`, the target
   bucket (400 `InvalidArgument` "there is no target bucket"), the deployment's settings
   (503 below level 12, or on a node not given them), the sub-bucket `p`, and the depth;
   the first refusal ends the Put and nothing is saved.
6. **Later changes.** A target sub-bucket removed after the rule was saved is a skip
   `no_target_sub_bucket`, and is never made again: re-creating it would undo whoever
   removed it, and its policy. A depth lowered later is a skip `sub_bucket_too_deep` for
   new items; item sub-buckets already there are reused. Open for Albie: whether a
   missing target should be made again.
7. **Try a name** reports the target sub-bucket and a `target_key` that begins with it
   (`<p>/<item>/` and a UUID of zeros); it checks neither `p` nor the depth.
8. **The tree.** The console shows the target bucket as the root of a tree of its
   sub-buckets - folders, never objects - all collapsed at first; opening or choosing a
   node reads its children by `listSubBucketPages` with `parent` (100 a page, Load more,
   a filter). The tree learns that a node has no children only by reading them: the
   contract carries no `has_children`, which could reveal sub-buckets the caller may not
   see. A node at the deployment's depth is shown but cannot be chosen (its items would
   be too deep). It is our own React component in the look of Albie's screenshot, with
   the Bootstrap 5 classes and bootstrap-icons already bundled - not the jQuery
   "bootstrap-treeview" plugin, which needs jQuery and Bootstrap 3, is unmaintained, and
   would be a new dependency; nothing comes from a CDN. A WAI-ARIA tree with one tab stop
   (the arrows, Home, End, Enter, Space, type-ahead and `*`). As built: a rule saved with
   a path opens the tree along it, finding each level by name (`prefix`) where it is
   beyond the first page; a newer read of a level gives up the older and a late answer
   is dropped; a level that cannot be read says so (403, or 503 below level 12) and can
   be read again; a breadcrumb under the tree shows `bucket › a › b ›
   <item>/<GUID>.<ext>`. Choosing the root means the bucket itself
   (`target_sub_bucket` left out).
9. **No new** flag, port, chart value or event type; the reasons are added to
   `TransformSkip.reason` and the metric's `reason` label.

## Consequences

- One more read per copy: the item's sub-bucket is looked up under `p`.
- A rule into a sub-bucket cannot be saved on a cluster below level 12, and a cluster
  with such a rule cannot go back to schema 11.
- Until every node is at level 12, a node of the release before (0.9.0) that is sent a
  rule with `target_sub_bucket` ignores the field, saves the rule into the target bucket
  itself and answers 200: set such rules only once `GET /settings/sub-buckets` answers
  200. The console offers the tree only then (a caller refused that read, 403, is offered
  it with a note), and after each save compares the target sub-bucket of every rule
  answered with what it sent, saying when an older node ignored it
  (`TestRollingUpgradeFromSchema11ToSchema12` records the older node's answer).
- A sub-bucket removed under a rule stops its copies until the rule is changed.
- Residual: an item's sub-bucket can be made and the copy then refused - by a Deny on the
  copy's key that the creation, asked on `<p>/<item>/`, does not meet, by a policy changed
  between the two, or by the target's quota. The sub-bucket stays, empty and without a
  policy; the next object of that item reuses it.
- Residual: a target sub-bucket removed under a rule is never made again (item 6), so
  the rule's copies stop, counted as `no_target_sub_bucket`, until its owner changes the
  rule or someone makes `p` again. Open for Albie.

## Alternatives considered

- **The path in the existing field of the target bucket** (`target_bucket: "b/p"`): the
  field is a bucket name everywhere, and older members would read it as one.
- **Version 2 for every document after the upgrade**: changes the bytes of every stored
  rule set and the schema-11 golden, for no gain.
- **Create a missing target sub-bucket at Put or at copy time**: undoes a removal and its
  policy (item 6).
- **A `has_children` hint in the list**: leaks sub-buckets the caller may not see.

## Amended by ADR-0047

ADR-0047 item 10 (2026-12-18, PLAN Goal AQ) adds, at entry schema 14, a target prefix and a
target suffix: sub-buckets between the target sub-bucket and the item and below the item,
made when missing as the item is (items 3 and 6 hold for them; the target sub-bucket is
still never made), bounded by 959 bytes of path, in a transformations document of version
3. What is written above is unchanged for a rule without them.

## Amended by ADR-0049 (accepted 2026-12-20)

ADR-0049 (PLAN Goal AS), accepted, amends item 2: below the target sub-bucket `p` a rule
may put a target template, whose directories are sub-buckets made when missing as the
item's is; `p` is still never made. A rule with a template, a name builder or
`exclude_nested` is a document of version 4, accepted only at entry schema 15.
