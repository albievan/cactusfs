# ADR-0056: Testing a target, and a target scoped to sub-buckets (entry schema 18)

- **Status:** proposed (2026-12-24, PLAN BN.0; Goal BN). Nothing of it is built. The
  choices below are defaults on the stricter reading until Albie answers open questions
  135 to 142 of the threat model. To be accepted as built at PLAN BN.11.
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0023 (entry schema 5: targets, their `buckets`, outbound
  connections), ADR-0025 (bucket notifications: delivery, classes, the error's words in
  the log only), ADR-0039 and ADR-0047 (nested sub-buckets, paths of at most 959 bytes),
  ADR-0045 (`SubBucketTree`).
- **Amends:** ADR-0023 ("Targets": `buckets` gains `bucket/sub/path` entries) and
  ADR-0025 (a test message; delivery judged by key as well as bucket).
- **Entry schema 18, shared with ADR-0057 (PLAN Goal BO): one rise, one release.** BN's
  scoped `target.put` and BO's delivery report on `outbox.ack` are both schema 18, and
  are released together. **One-way once a scoped target is stored**: deploy only at
  Albie's word, with a copy of the metadata taken first.

## Context

Albie, 2026-12-24: "on the Target page i need a test button to make sure the target
works, then when the user select the bucket it needs to work the same as [the
Transformations target bucket] i.e. select root level bucket and then build the tree
structure for the user to select which bucket/subbuckets needs to send notifications"

1. A target (ADR-0023) is defined by `cluster-admin` (`admin:PutTarget`); whether it
   works is learned only when a real change is delivered, or fails and stalls it. The
   status of a target says a class, never an error's words (ADR-0025).
2. A target's `buckets` holds names and `*` patterns (`validPattern`: 1 to 63
   characters of a bucket name and `*`; at most `MaxTargetBuckets`, 1000). `Admits(bucket)`
   decides whether a bucket's rules may name it; apply refuses a document naming a
   target that does not admit its bucket, and refuses a replacement of a target that no
   longer admits a bucket whose documents name it. At delivery `notSent` passes an item
   whose bucket the target no longer admits. Nothing narrower than a bucket exists.
3. The page is Settings > Notification since Goal BP.

## Decision

### The test

1. **`POST /targets/{name}/test`** (`testTarget`), action `admin:TestTarget` on
   `arn:cactusfs:admin:::target/<name>`. Among the built-in roles only `cluster-admin`
   holds it (`admin:*`); it begins with neither `Get` nor `List`, so `auditor` does not
   (open question 142: no).
2. **Only a target that is defined is tested.** An unsaved body is never sent anywhere:
   it would make the cluster a probe of any address, without the record a definition
   leaves (open question 136). The console offers "Define and test" (a PUT, then the
   test) and disables "Test" while the form has unsaved changes.
3. **Run where delivery runs: on the leader.** A follower forwards the call over a new
   node RPC, `NodeService.TestTarget`, on mutual TLS 1.3. The leader reads the target
   with a consistent read and builds a **fresh publisher from the same factory** as the
   delivery worker - the same egress guard (ADR-0023, "Outbound connections": no
   redirect, the resolved address checked in the dialer), the same TLS verification, the
   same credential and signature. The worker's publisher, cursor and back-off are not
   touched, so a test neither delays nor reorders a delivery.
4. **What is sent.** A webhook gets a message in the shape of S3's `s3:TestEvent`, of the
   event type `cactusfs.target.test.v1` (written in `api/asyncapi/events.yaml`; sent to
   targets only, never on the internal bus or through the outbox), signed as every
   message is, carrying the target's name and a `test_id` (open question 139), and no
   bucket, key or object data. A NATS target gets one publish to its subject, awaiting
   JetStream's ack. Kind `s3` is not tested: 400 (open question 135).
5. **The answer** is 200 `{result: ok|failed, class?, test_id, took_ms}` - the class of
   `internal/domain/delivery/class.go` when it failed (`connect`, `tls`, `timeout`,
   `auth`, `rejected`, `server`, `redirect`, `egress_refused`, `no_stream`, `internal`).
   Never the endpoint, never the error's words: they stay in the leader's log, as
   ADR-0025 has it for deliveries. 404 for a target that is not there (asked after
   authorization, so who may not test learns nothing); 400 for kind `s3`; 429; 503 when
   the leader is unknown or of an older release (it has no `TestTarget`).
6. **Bounded:** 15 s a test; on the leader, one test in flight and 6 a minute a target,
   30 a minute the deployment, 10 a minute a caller; over them 429 with `Retry-After`
   (open question 140). The counts are the leader's, in memory; a change of leader starts
   them again.
7. **Audited:** every test is a record `admin:TestTarget` on the target's resource,
   details `{change: test, result, class}` and the endpoint details of ADR-0057
   (`delivery.EndpointDetails`: the origin and whether a path is set, never the path).
   `Idempotency-Key` is accepted and has no effect: a test is never replayed from a kept
   answer.
8. **Observability:** `cactusfs_target_tests_total{kind,result,class}` and a span; no
   label names a target, a bucket or an endpoint.

### Scope by sub-bucket

9. **`buckets` gains entries `bucket/sub/path`** (`delivery.ScopeEntry`): a literal
   bucket name (no `*`), `/`, and a sub-bucket path as `bucket.ValidateDeepSubBucketPath`
   accepts it; no `*`, no trailing `/`; at most 1023 bytes. The list stays at most 1000
   entries (`MaxTargetBuckets`) and gains a bound of 64 KiB in all. Names and patterns are
   unchanged. No entry with `/` for kind `s3`: replication has its own filters, and a
   resync walks whole buckets. No new field: see "Rolling upgrades" for why.
10. **Two questions, two functions.**
    - `Admits(bucket)` - may a bucket's rules name the target: a whole-bucket match (a
      name or a pattern), or any entry of that bucket. Apply keeps asking it where it
      does today (a document's put, a target's replacement).
    - `AdmitsKey(bucket, key)` - is a change delivered: a whole-bucket match, or a key
      under `path/` of an entry of that bucket. A target without an entry with `/`
      answers as `Admits` does. `AdmitsKey` implies `Admits`.
11. **Enforced twice.** In apply, where outbox rows are made (`consumersOf`): a
    notification consumer whose target does not `AdmitsKey` the change's key is dropped,
    so no row is made for it (this reads the target record in apply, one read per
    matched target and change). Again at delivery (`notSent`): an item the target no
    longer `AdmitsKey` is passed `rejected`, as one of a bucket no longer admitted is
    today, so rows made before a narrowing are not sent.
12. **Existence.** A new sub entry must name a sub-bucket that exists when the target is
    put (400 naming the entry by its index); entries already stored are not checked
    again (open question 138). Afterwards an entry is a prefix: a sub-bucket removed
    after the target names it leaves the entry in place, still covering keys under
    `path/`, and one made again under that name is covered (open question 137) - as
    ADR-0018 has it for tag rules confined to a sub-bucket.
13. **Narrowing.** Replacing `b` by `b/sub` keeps `Admits(b)`, so the documents of `b`
    still name the target, and their changes outside `sub/` stop being delivered from
    the replacement on. A rule whose prefix lies outside every sub-bucket of its target
    is accepted and delivers nothing; the console says so (open question 141).
14. **The console.** The scope picker: choose a bucket, then tick the bucket itself (the
    root, the whole bucket) or sub-buckets in `SubBucketTree` with a new `multiple`
    mode (`aria-multiselectable`, ticks, covered descendants shown, keyboard); several
    buckets; names and patterns still typed ("Add a name or pattern"); an empty list
    means audit only. The single-choice mode of ADR-0045 is unchanged. Nothing is
    decided in the console.

## Rolling upgrades

- **Entry schema 18** (`entrySchema18`, `stateSchema18`, `MetadataVersion` 18), one rise
  with ADR-0057. A `target.put` whose `buckets` holds an entry with `/` is schema 18 by
  what it is, and is proposed only at metadata level 18; below it the API answers 503.
  `Validate` accepts scope entries from schema 18 on.
- **Why no new field.** A field `sub_buckets` would be dropped by the decoder of an older
  member, which would then hold the target as admitting the whole bucket - a scope
  silently widened. In `buckets`, an older member's `validPattern` refuses `/`: it fails
  closed. The level rule keeps such an entry from being proposed while an older member
  remains.
- **One-way.** Once a scoped target is stored, the state is of schema 18 and a member of
  the release before cannot open it. Upgrade only at Albie's word with a metadata copy;
  `TestRollingUpgradeFromSchema17ToSchema18` from caed58cd proves the way up.
- **The test** needs the leader of this release; through an older leader it is 503 and
  the console says "the leader is of an older release".

## Consequences

- Testing is a way to make the cluster send to a defined target on demand; it is
  bounded, audited, and needs the right to define targets in effect.
- Every notified change reads its target records in apply - one bbolt read per matched
  target.
- A target narrowed to sub-buckets keeps its documents; their changes outside the scope
  are dropped without a word to the bucket's owner, beyond the console's note.
- A metadata copy is needed before the release, and no rollback once a scoped target is
  stored.

## Alternatives considered

- **Testing an unsaved definition.** Refused: a probe of any address with no record of
  it (item 2).
- **Testing on the node asked.** Refused: the node that leads is the one that delivers;
  its egress, DNS and certificates are what must work.
- **The error's words in the answer.** Refused: they may name an endpoint or a
  credential (ADR-0025).
- **A new field `sub_buckets` on the target.** Refused: dropped by older decoders, which
  widens the target (see "Why no new field").
- **Scope on the bucket's rules (their `prefix`) alone.** The rule is the bucket owner's;
  the scope is the target administrator's limit, as `buckets` is.

## Tests

- Domain: `ScopeEntry` and `validScopeEntry` tables; `FuzzScopeEntry`, `FuzzAdmitsKey`
  (AdmitsKey implies Admits; a sub entry never admits outside `path/`; a list without
  `/` answers as today); a test tying the path rule to `bucket.ValidateDeepSubBucketPath`;
  `delivery.TestMessage` pinned by a golden file.
- raftmeta: schema-18 golden frozen, 5 to 17 unchanged; a scoped `target.put` refused
  below 18; `consumersOf` drops consumers outside `AdmitsKey`.
- Use cases: existence of new entries; `notSent` by key; the test's authorization before
  lookup, limits, classes, audit.
- Adapters: the webhook and NATS test messages; the node RPC; leak tests (no endpoint,
  path, secret or error word in an answer, a record or a metric).
- Binary and integration: an httptest TLS receiver (ok, `auth`, `connect`, scoped
  delivery); `TestTargetsAreTestedAndScopedToSubBuckets` on four nodes with the leader
  killed; the rolling upgrade from schema 17.
- Console: the multi-select tree, the scope picker, the Test buttons.

## Open questions (threat model 135 to 142)

135. Testing kind `s3` targets (default: not tested, 400).
136. Testing before defining (default: no; "Define and test").
137. A sub-bucket removed after a target names it (default: the entry stays, a prefix).
138. Existence checked only for new entries (default: yes).
139. The test message carries the target's name (default: yes).
140. The rate-limit numbers (default: one in flight and 6/min a target, 30/min the
     deployment, 10/min a caller).
141. A rule whose prefix lies outside every sub-bucket of its target (default: accepted,
     delivers nothing, said by the console).
142. May `auditor` test? (default: no).
