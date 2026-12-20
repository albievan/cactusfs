# ADR-0044: Name transformations - copies into sub-buckets by a file's name

- **Status:** accepted (2026-12-15, PLAN AJ.13); implemented by PLAN AJ.3 to AJ.12 - the
  domain (`internal/domain/bucket/transform.go`), entry schema 11 (ADR-0043), the use
  cases (`app.TransformService`, `app.TransformExecutor`, the delivery of `t:<bucket>`,
  Run now), the contract and the handlers, the metrics, the status over node RPC, the
  console's builder, and four nodes across a change of leader. Proposed 2026-12-14
  (PLAN AJ.0); what was decided while it was built is written in below. Amended by
  ADR-0045 (accepted 2026-12-15, PLAN Goal AK): a rule may copy into a sub-bucket of its
  target, the item one level down, as a document of version 2 at entry schema 12 (see the
  end of this record). Amended by ADR-0049 (proposed 2026-12-18, accepted 2026-12-20, PLAN AS.13; PLAN Goal AS): items 2,
  3, 8, 10 and 11 (see the end of this record).
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0006 (the single authorizer), ADR-0011 (bucket configuration),
  ADR-0017 and ADR-0043 (sub-buckets, without a limit), ADR-0023 (the delivery outbox),
  ADR-0024 (quotas), ADR-0027 (the mark of ended sessions), ADR-0040 and ADR-0041
  (activities).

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
   `Transformations{Version, Owner, SetAt, Rules}`, 1 to 100 rules; removing them is a
   DELETE. A rule is `{ID, Label, Enabled, Prefix, Pattern, TargetBucket}`. Its ID is
   random and made by the server when the rule is made, and kept while it is edited; an
   ID the bucket does not have is refused (400), so a client cannot choose one and make
   the names of copies guessable. `Owner` is who set the rules, as they authenticated -
   an `activity.Initiator`: a console user, an API key and its owner, or the root key;
   never the node's service. Setting needs `s3:PutBucketTransformation` on the source and
   `s3:PutObject` on each target; reading needs `s3:GetBucketTransformation`. Setting and
   removing are audited (the number of rules, the targets, the owner). Whoever saves the
   rules becomes their owner.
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
   write) - not its version ID. The same write under the same rule always names the same
   target, and every later write of the key another - also in a bucket that keeps no
   versions, where every write's version ID is `null`, so an overwrite is copied again
   rather than taken as done; the rule's random ID salts it, so the name cannot be
   guessed from the source's name.
4. **New objects, from the outbox.** Where a put or a completed upload of a version that
   is not a replica is applied in a bucket with transformations, the state machine
   writes an outbox row for the internal consumer `t:<bucket>` (ADR-0023, schema 11; the
   replicated cursor `t:<bucket>` is made with the first document). The delivery worker
   of the node that leads runs a loop for each such cursor, in its leader's session:
   **waves of at most 4 rows** (`app.TransformParallel`), never two of one key; a row is
   acknowledged only once every enabled rule gave an outcome, so delivery is at least
   once across restarts and changes of leader. **A held row re-reads its rules** after
   each failed round, so a rule turned off is honoured at once. A row that has failed 10
   times in a row and for **24 hours** (`app.TransformGiveUpAfter`) is given up
   (`gave_up`, counted; Run now copies it later). That clock is kept per leader session:
   a change of leader starts it again, so a row is tried for longer, never shorter, and a
   cluster whose leader changes more often than daily keeps such a row stalled - its
   status says so - until it heals or the rules change (residual). A stalled bucket holds
   up no other bucket and no target. An attempt is given the delivery timeout plus as
   long as the object's size takes at 64 KiB/s, without replication's floor of a day.
5. **Existing objects, by Run now.** `POST /buckets/{bucket}/transformations/runs` starts
   an activity `transform-run` (ADR-0040) that walks the bucket, or a prefix of it, under
   the governor, with the rules as they were at its start; one run a bucket at a time.
   It needs the caller's `s3:PutBucketTransformation` on the source (starting copies
   changes what the rules do), `s3:ListBucket` of the walk, and the caller's
   `s3:GetObject` on `<bucket>/<prefix>*`, so that nobody makes the owner copy what the
   caller may not read; the copies are still made as the rules' owner. The activity
   counts `Copied` and `Already` beside the refusals ("copied 3, already 3"), carried by
   the contract and by node RPC. Like every activity but a deletion it is held in its
   node's memory: only deletions are resumed from the activity store (ADR-0041).
6. **As whom.** The owner of the rules, rebuilt as they are now at each copy, as an
   activity's initiator is (ADR-0041 item 5), with no request conditions (a policy on
   `aws:SourceIp` judges a copy without one): an API key within its bound, and stopped
   when it is revoked or expires or its owner is removed or disabled; a root owner only
   while the root key is the same. Every read of the source, creation of a sub-bucket and
   write of the copy passes the single authorizer. The copy reads the current object
   with `s3:GetObject` (not `s3:GetObjectVersion`) and keeps its tags, so the owner also
   needs `s3:GetObjectTagging` on the source and `s3:PutObjectTagging` on the target.
   There is no service principal.
7. **A console owner, and the end of their sessions.** A password-change mark (ADR-0027)
   ends what was made at or before it plus `PasswordChangeMargin` (5 s): sessions, as
   before, and now activities and rules set through the console, since the two times may
   come from two gateways' clocks. While the mark is there (48 h) such rules give
   `owner_gone`. When a user's sessions are ended - a password changed or reset, the user
   disabled or revoked - the mark is written, the sessions ended and the keys revoked
   first; only then are the rules the user set through the console turned off for good
   (`TransformService.StopOwner`, audited as the system), so the stop does not lapse
   when the mark is swept. A stop that fails never holds up the revocation: the API says
   the change was made and the rules were not stopped (503 `OwnedNotStopped` for a change
   of a user or a reset's confirmation; 200 with `transformations_not_stopped: true` for a
   revocation), and the node retries it in the background (`app.OwnedStopper`, 5 s
   doubling to 5 min) until it succeeds or the mark's 48 h run out, when it gives up and
   audits that it did. Residual: the retry lives in the node's memory - a restart within
   the 48 h loses it silently, and the rules act again once the mark expires; a durable
   retry needs a replicated field (open for Albie). The document is rewritten without a
   condition, as every bucket configuration is: a Put landing in between is overwritten.
   A mark that cannot be read is `ErrUnavailable`, never "no mark". An API key's rules
   stop with the key.
8. **Idempotent.** The executor looks the sub-bucket up before it creates one, and
   "already exists" is success - Albie's "check if the sub bucket exists", decided where
   the entry is applied (ADR-0038 item 5). The copy is an ordinary write - encrypt,
   erasure-code, quorum, Raft commit - with `IfAbsent` (`put_object.if_absent`): it
   commits only if its key holds no live object, decided where it is applied after the
   data-ID check, so each attempt writes under a fresh data ID. A second delivery of the
   same row, a new leader, or Run now over a copied object finds the key taken and counts
   the copy `already`.
9. **What a transformation never does.** It never takes as input a version a
   transformation made (`transform_output`), or one that arrived by replication
   (`replica`): no loops. It copies, never moves: the source stays. It does not read
   SSE-C objects (it has no customer key). It does not lift a lock, nor ask for the
   bypass. It does not exceed a quota: the target's quota is checked as for any write.
10. **Outcomes and reasons.** Each rule applied to an object is `copied`, `already` or
    `skipped` with a fixed reason; an error is retried. The reasons are `no_match`,
    `owner_gone`, `access_denied`, `no_target_bucket`, `quota`, `sse_c`,
    `transform_output`, `replica`, `source_gone` (the row's version is no longer current:
    the newer write has its own row), `rejected` (a refusal of the copy's own - its
    metadata, its tags, the state of the bucket - that a retry would not change) and,
    from the outbox only, `gave_up`. A skip passes the row and is counted; unavailable
    and internal errors are retried with the outbox's back-off. One full target does not
    hold up the rest. A reason never carries a key, a name or the text of an error.
11. **Lineage.** A copy carries user metadata `cactusfs-transform-rule` (the rule's ID),
    `cactusfs-source-version`, `cactusfs-source-name` and `cactusfs-sequence` (the digit
    Albie's names end with, which the new name no longer shows). A version carrying
    `cactusfs-transform-rule`, in any case, is a transformation's output (item 9): a
    client that sets it on its own object keeps that object from being transformed, and
    affects nothing else.
12. **Status and metrics.** `GET /buckets/{bucket}/transformations/status` is answered by
    the leader from its worker and by any other node through `NodeService.TransformStatus`
    over mutual TLS (port label `transform_status`): a state (`ok`, `retrying`,
    `stalled`, or `unsupported` for a leader of an older release), pending, the oldest
    pending, the last success, copied, already, the skipped as a list of
    `{reason, count}`, failed, lost, and the class of the last error, never its words -
    counted since the node that leads came to lead. Metrics:
    `cactusfs_transform_copies_total{outcome,reason}` (the outbox and the runs of this
    node) and `cactusfs_transform_pending` (the leader's, every bucket together: no metric
    names a bucket).
13. **The contract.** `GET/PUT/DELETE /buckets/{bucket}/transformations`,
    `POST .../transformations/test` ("Try a name": what each rule makes of a name; it
    accepts an `Idempotency-Key` and stores nothing), `GET .../transformations/status`
    and `POST .../transformations/runs` (202 with the activity and `Location`). Activity
    kinds `transform` and `transform-run`.
14. **No new** dependency, flag, setting, port of its own, chart value or event type. A
    copy's put has its own event, as any put.

## Consequences

- Every upload into a bucket with rules writes one more outbox row; a copy costs a read
  and a write of the object.
- A copy is made as its rules' owner, so removing the owner's access stops the rules; the
  status shows the refusals.
- A copy cannot be told from its source by name; its lineage is in its metadata.
- Changing a rule's pattern makes new copies for objects run again (the UUID binds the
  rule ID, not the pattern): the old copies stay. Recorded, not prevented.
- Every item a rule finds may make a sub-bucket, and nothing bounds their number
  (ADR-0043): the metadata grows with them (threat model, open question).
- Evidence: `TestNamePatternMatch`, `TestTargetKeyProperties`, `FuzzNamePattern`,
  `FuzzTransformations`, `FuzzTransformConsumer` (`internal/domain/bucket`);
  `TestAlbiesExample`, `TestAnOverwriteIsCopiedAgain`,
  `TestARuleIntoItsOwnBucketDoesNotLoop`, `TestApplySkips`,
  `TestAnExistingSubBucketIsReused`, `TestTransformDeliveryRetries`,
  `TestATransformThatStallsHoldsUpNoTarget`, `TestAHeldRowFollowsItsRules`,
  `TestRunNowAsksWhatTheCallerMayRead`, `TestOnlyDeletionsAreResumed`,
  `TestEndedSessionsStopRulesForGood`, `TestAFailedStopStillEndsSessionsAndKeys`
  (`internal/app`); `TestANodeWiresTransformations`, `TestTransformStatusFromAnyNode`
  (`cmd/cactusfs`); `TestTransformationsAcrossTheCluster` (four nodes, the leader killed
  after 106 of 500 uploads: 503 copies of 503 current versions, none twice, Run now all
  `already`, a revoked key stops the copies; PLAN AJ.12).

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
- **A durable stop of a console owner's rules** (a field on the user record): a change of
  a replicated format for one retry; left open (item 7).

## Amended by ADR-0045 (2026-12-15)

The decision above is kept as it was made; this says what changed. A rule may name a
target sub-bucket `p`, a path of 1 to 14 segments (`target_sub_bucket`): its copies go to
`<target>/<p>/<item>/<uuid>.<ext>` and the item is made as the nested sub-bucket
`p/<item>` (ADR-0039), looked up first and reused when it is there, as item 8 has it one
level up. `p` must exist when the rules are saved - after `s3:PutObject` on
`<target>/<p>/*` is allowed and the target bucket is found - and is never made by a
transformation; one removed later is the skip `no_target_sub_bucket`, and an item that
would be deeper than the deployment's setting the skip `sub_bucket_too_deep`. A rule set
with a target sub-bucket is a document of version 2, accepted only at metadata level 12
(503 below it); a rule set without one is version 1, byte for byte as before. The
console chooses `p` from a tree of the target's sub-buckets.

## Amended by ADR-0049 (accepted 2026-12-20)

ADR-0049 (PLAN Goal AS), accepted and in force for rules of document version 4 at metadata level 15, amends:

- **Item 2.** A rule may describe the file name with a name builder (`name`) instead of a
  pattern: ordered parts of a fixed length or "the rest", each with a class and a role
  (item, sub-bucket, sequence, ignored, literal). Matching stays one linear pass, never a
  regular expression; a pattern is one shape of the builder, held to the same answers by a
  property test, and a rule with one keeps its bytes.
- **Item 3.** A rule may name its copies by a target template (`target_template`), which
  may number them (`{n}`) instead of a UUID; the template must keep two copies apart. The
  key of a rule without one is unchanged.
- **Items 8, 10 and 11.** The directories of a template are sub-buckets made when missing,
  as the item is; a numbered copy whose key is taken by an object without the rule's
  lineage is skipped as `target_taken`; numbers are claimed through Raft (entry schema
  15), new objects in commit order and existing ones in key order at their first Run now.

What is written above is unchanged for a rule without `name`, `target_template` or
`exclude_nested`.
