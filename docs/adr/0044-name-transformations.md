# ADR-0044: Name transformations - copies into sub-buckets by a file's name

- **Status:** proposed (2026-12-14, PLAN AJ.0).
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0006 (the single authorizer), ADR-0011 (bucket configuration),
  ADR-0017 and ADR-0043 (sub-buckets, without a limit), ADR-0023 (the delivery outbox),
  ADR-0024 (quotas), ADR-0040 (activities).

## Context

Albie: "I also want to be able to run transformations based on the name of the file and
then copy it to a target bucket e.g filename 0231231.jpg needs to be transformed the
first 6 characters can be a item unique no and the last character is a number between 0
and 9 the first 6 characters are the sub bucket name and needs to be created in the
bucket specified the copy the file to that new bucket and change the name of the file to
use n Guid as the bane and keep the extension." And: "Some of the items will have the
same sub bucket so you need to check if the sub bucket exists before you create it."

So: a rule of a source bucket reads an object's file name, finds an item and a sequence
digit, and copies the object into a target bucket under the sub-bucket of the item, with
a GUID for a name and the extension kept. It must run on every new object, and on the
objects already there when asked, without making two copies and without letting anyone
do through a rule what they could not do themselves.

## Decision

1. **The rules are a configuration of the source bucket**, kind `transformations`
   (ADR-0011), set only by an entry of schema 11 (ADR-0043):
   `Transformations{Version, Owner, SetAt, Rules}`, at most 100 rules. A rule is
   `{ID, Label, Enabled, Prefix, Pattern, TargetBucket}`; its ID is random, made when
   the rule is made, and kept while it is edited. `Owner` is who set the rules, as they
   authenticated (a user, or an API key and its owner). Setting needs
   `s3:PutBucketTransformation` on the source and `s3:PutObject` on the target; reading
   needs `s3:GetBucketTransformation`. Setting and removing are audited.
2. **A pattern of fixed parts, not a regular expression.** The file name is the part of
   the key after the last slash, under the rule's prefix. A pattern is
   `{ItemLength 1..63, ItemClass digits|alnum, SequenceLength 0..9, Extension
   required|optional|none}`: the name is exactly an item of N characters of its class,
   then M digits, then, when there is one, a dot and an extension of 1 to 16 letters and
   digits (`none`: a name with a dot does not match). Matching is one linear pass.
   An item of letters is lower-cased; an item that is not a valid sub-bucket name after
   that is not matched. Albie's example is item 6 digits, sequence 1, extension required:
   `0231231.jpg` gives item `023123`, sequence `1`, extension `jpg`.
3. **The target key** is `<item>/<uuid>.<ext>`, or `<item>/<uuid>` without an extension.
   The UUID is an RFC 9562 version-8 UUID from SHA-256 of the rule's ID, the source
   bucket, the key and the write's data ID (`object.Version.DataID`, generated for every
   write). The same write under the same rule always names the same target, and every
   later write of the key another - also in a bucket that keeps no versions, where every
   write's version ID is `null`, so an overwrite is copied again rather than taken as
   done; the rule's random ID salts it, so the name cannot be guessed
   from the source's name.
4. **When it runs.** New objects: where a put or a completed upload of a version that is
   not a replica is applied in a bucket with transformations, the state machine writes an
   outbox row for the internal consumer `t:<bucket>` (ADR-0023, schema 11). The delivery
   worker on the node that leads takes the rows - at least once, across restarts and
   changes of leader - up to 4 at once and never two of one key. Existing objects: "Run
   now" starts an activity `transform-run` (ADR-0040) that walks the bucket under the
   governor.
5. **As whom.** The owner of the rules, rebuilt as they are now at each copy, as an
   activity's initiator is (ADR-0041 item 5): an API key within its bound, and stopped
   when it is revoked or its owner removed. Every read of the source, creation of a
   sub-bucket and write of the copy passes the single authorizer. There is no service
   principal.
6. **Idempotent.** The sub-bucket is created when it is missing; "already exists" is
   success - Albie's "check if the sub bucket exists", decided where the entry is applied
   (ADR-0038 item 5). The copy is an ordinary write - encrypt, erasure-code, quorum, Raft
   commit - with `if_absent`: it commits only if its key holds no live object. A second
   delivery of the same row, a new leader, or Run now over a copied object finds the key
   taken and counts it done.
7. **What a transformation never does.** It never takes as input a version a
   transformation made, or one that arrived by replication: no loops. It copies, never
   moves: the source stays. It does not read SSE-C objects (it has no customer key). It
   does not lift a lock, nor ask for the bypass. It does not exceed a quota: the target's
   quota is checked as for any write.
8. **Reasons.** A refusal that cannot heal by itself - denied, no target bucket, quota
   exceeded, SSE-C, a source gone - passes the row and is counted per reason in the
   bucket's status; unavailable and internal errors are retried with the outbox's back
   off. One full target does not hold up the rest.
9. **Lineage.** A copy carries user metadata `cactusfs-transform-rule` (the rule's ID),
   `cactusfs-source-version`, `cactusfs-source-name` and
   `cactusfs-sequence` (the digit Albie's names end with, which the new name
   no longer shows). A version carrying `cactusfs-transform-rule` is a transformation's
   output (item 7).
10. **No new** dependency, flag, setting, port of its own, chart value or event type. A
    copy's put has its own event, as any put.

## Consequences

- Every upload into a bucket with rules writes one more outbox row; a copy costs a read
  and a write of the object.
- A copy is made as its rules' owner, so removing the owner's access stops the rules; the
  status shows the refusals.
- A copy cannot be told from its source by name; its lineage is in its metadata.
- Changing a rule's pattern makes new copies for objects run again (the UUID binds the
  rule ID, not the pattern): the old copies stay. Recorded, not prevented.

## Alternatives considered

- **A subscriber of the in-process event bus.** At most once per node (PLAN Decisions,
  milestone 3): a restart or a change of leader would lose copies.
- **Periodic scans of every bucket with rules.** A walk of everything to find what is new;
  the outbox already says what is new.
- **A random UUID (version 4).** A redelivery or a new leader would make a second copy
  under another name.
- **A service principal** (as lifecycle's, ADR-0013). Lifecycle only removes, within its
  own bucket; a transformation writes into another bucket and creates sub-buckets, which
  a principal no policy binds would let anyone who may set rules do anywhere.
- **Regular expressions.** Hard to build in a form, and a pattern with back-tracking is a
  way to spend the leader's time; the fixed parts cover the example and are linear.
