# ADR-0043: Sub-buckets without a limit (entry schema 11)

- **Status:** accepted (2026-12-14: Albie's answer "remove the limit" is his approval of the
  schema change; proposed in PLAN AJ.0); implemented (PLAN AJ.4 to AJ.12): the ports and
  entry schema 11 (AJ.4, AJ.5), the authorizer and the paged lists (AJ.6, with the rules
  of its review in items 2 and 4), the contract (AJ.9), the console's pages (AJ.11), and
  four nodes with a rolling upgrade from schema 10 (AJ.12). Amends ADR-0017 ("at most 10
  a bucket") and ADR-0038 (item 5, the creation decided where it is applied). Amended by
  ADR-0039 (2026-12-15, PLAN Goals AC and AK): nested sub-buckets at entry schema 12, a
  chain read a level at a time, and `parent` on the paged list (see the end of this
  record).
- **Deciders:** Albie (the goal and the answer below, which is also his approval of the
  schema change), Claude (the design).

## Context

ADR-0017 allowed ten sub-buckets a bucket, because Albie had asked for ten. Goal AJ makes
a sub-bucket of every item a name transformation finds (ADR-0044): one bucket of a
catalogue may need tens of thousands. Asked about the limit, Albie answered: "Each item
becomes a sub bucket, remove the limit of the number of sub bucket that can be created.
Some of the items will have the same sub bucket so you need to check if the sub bucket
exists before you create it."

The limit is not a setting. It is counted where the entry is applied:
`applyPutSubBucket` in `internal/adapters/raftmeta/subbuckets.go` walks the bucket's
`subbuckets/<bucket>/` records and refuses an eleventh with `ErrTooManySubBuckets`
(`bucket.MaxSubBuckets`). Every replica applies the same entry by the same rule. A
release that stopped counting while another still counted would make an eleventh
sub-bucket on one replica and refuse it on the other: the replicas would diverge. So the
limit can only change with a new entry schema, refused until every member applies it
(ADR-0005), and that is the irreversible change CLAUDE.md asks Albie to approve. His
answer is that approval: there is no other way to lift the limit.

The limit also let several reads take every sub-bucket of a bucket at once. The
authorizer reads a bucket's policy and all its sub-buckets in one consistent read
(`ports.BucketAccessReader.GetBucketAccess`) and parses their policies; the list of
buckets and the search (ADR-0034) and the management API's `listSubBuckets`
(`maxItems: 10`) take the whole list. At ten that was cheap; at tens of thousands it is
not.

## Decision

1. **No count in a state of schema 11.** Once the replicated state is of schema 11, a
   `subbucket.put` creates a sub-bucket whatever the number the bucket has, whatever
   schema the entry itself was written in (item 5). No technical bound replaces the
   limit: names are unique within the bucket and each record is small. Below state 11 a
   bucket keeps at most 10, so a log replayed from before the upgrade is applied as it
   was. Creation stays decided where it is applied (ADR-0038
   item 5): a sub-bucket is created only if the bucket has none of that name, which is the
   "check if the sub bucket exists" Albie asked for, race-free.
2. **The authorizer reads one sub-bucket.** A new read,
   `ports.BucketAccessReader.GetSubBucketAccess(ctx, bucket, sub)`, returns the bucket's
   policy and only the sub-bucket the request's key or prefix lies in, in one consistent
   read. The decision is the one of ADR-0017 and ADR-0038; only what is read changes.
   Parsed sub-bucket policies are cached by their bytes in a bounded cache, never by a
   count of sub-buckets: at most half of the authorizer's bounds of entries and bytes,
   the one asked about least recently forgotten first. A request scope reads the
   bucket's policy once, with the first sub-bucket it is about; each other sub-bucket
   it comes to is a read of its own, and is decided beside the policy read first only
   when that read finds the same policy document - otherwise the request is refused
   (`ErrUnavailable`): a Deny moved from a sub-bucket into the bucket's policy between
   the two reads must not be missed by both.
3. **Lists are paged.** A new port read `ListSubBucketsPage(ctx, bucket, startAfter,
   namePrefix, limit)` and a new admin operation, `GET /buckets/{bucket}/subbucket-pages`,
   return at most 1000 names a page, after a name, filtered by a prefix. `listSubBuckets`
   is deprecated and answers the first 10 (raising its `maxItems` would be a breaking
   change for `oasdiff`). The visibility of buckets and the search walk pages.
4. **No decision from a partial list.** A page primes the authorizer only with the
   sub-buckets it holds, as present. It says that a key lies outside every sub-bucket
   only when it is all the bucket has - the first page, of no prefix, with nothing after
   it - and was read consistently. Any other key's sub-bucket is read, that one alone: a
   sub-bucket the page did not hold could carry a Deny. The search and the list of
   buckets read pages from the node's own copy of the state, which can be behind the
   leader; those pages are never taken as complete, so a sub-bucket the copy does not
   hold yet is read from the leader when asked about. What they decide from a page is
   whether a listing of a sub-bucket is allowed, which a sub-bucket's policy can only
   widen (a Deny cannot name a listing, ADR-0017): a page behind the leader can miss an
   Allow, never a Deny.

   A paged list of sub-buckets for a caller who sees only some of them names, as a
   continuation, only a sub-bucket they were shown, and only when another they are
   shown follows (it looks one ahead); only when the time of a call runs out is a
   continuation given without knowing that. When the time runs out before anything the
   caller may see is found, a caller who may not list the bucket is refused and the
   refusal audited, as one who sees nothing is - never told `ErrUnavailable`, which
   would say that the bucket is there. A search of one named bucket does the same.
5. **What else schema 11 carries.** One schema change, one rolling upgrade:
   - the configuration kind `transformations` (ADR-0044), set only by an entry of 11;
   - outbox rows for the internal consumer `t:<bucket>` (ADR-0023's outbox), written
     where a put or a completed upload of a version that is not a replica is applied, in
     a bucket that has transformations;
   - `put_object.if_absent`: a put that commits only when its key holds no live object,
     decided where it is applied (`ErrPreconditionFailed` otherwise).
   - the outbox cursor `t:<bucket>` of a bucket's transformations: made, at that entry,
     by the first transformations document a bucket is given; removed, with the rows only
     it held back, when the document is removed or the bucket deleted; acknowledged by an
     `outbox.ack` of schema 11 without results; a row pushed out at the bound is counted
     as lost to it once.

   Whether a put or a completed upload appends the row, and whether a `subbucket.put` is
   counted, follows the schema of the **state** where the entry is applied, not the
   entry's own byte: in a state of schema 11 a put encoded at schema 4 appends the row and
   a `subbucket.put` encoded at schema 8 is not counted; below state 11 nothing appends
   (no transformations document can exist there) and the eleventh is refused. This is
   deterministic - the state's schema is replicated and raised, in log order, by the first
   entry of schema 11 before that entry is applied, and the release of schema 10 cannot
   open a state of schema 11 - and it leaves no gap for a proposer, or a newly elected
   leader that has not yet applied all that was committed, that writes a put in an older
   schema after a document of transformations. From level 11 these entries are still
   written as schema 11 (`writtenAt`, and the leader re-encodes them), which only brings
   the state to 11 as early as it can be. A state of schema 11 keeps the cluster at level
   11 while a member has not registered (one just added): the release of schema 10 cannot
   open it.
6. **Rolling upgrade.** `entrySchema11`, `MetadataVersion = 11`. Below level 11 (a member
   of an older release remains) nothing of schema 11 is proposed: an eleventh sub-bucket
   is still refused, transformations cannot be set, and `if_absent` answers
   `ErrUnavailable`. The first entry of schema 11 makes the state schema 11, which the
   release of schema 10 refuses to open: the change is one-way, as schema 10's was. The
   entries of schema 11 are pinned (`testdata/schema11.golden.txt`); the goldens of 8 and
   10 do not change. The upgrade is tested from the binaries of `bd199f4` (build 409) to
   this release on a four-node cluster.

   **Operator note.** Going back to the release of schema 10 is possible only until the
   first write after every member has registered schema 11: from then on every put is an
   entry of schema 11, the state is of schema 11, and the release of schema 10 refuses to
   open it. Take a snapshot of the metadata before upgrading the last member if a way back
   may be needed.
7. **Goal AC moves to schema 12.** Schema 9 stays reserved (ADR-0041) and is refused by
   every binary; the number ADR-0039 stays kept for AC, whose schema is now 12.

## Consequences

- Metadata grows with the sub-buckets: one record each, a policy at most
  `iam.MaxPolicyBytes`. Twenty thousand without policies are a few megabytes of state.
- Authorizing a request costs one sub-bucket record, not the bucket's list: it does not
  grow with the number.
- The list of buckets filtered by access (ADR-0034) and the search cost a walk of pages
  for a caller who sees a bucket only through its sub-buckets; that cost grows with the
  number, and is bounded per page.
- Clients of `listSubBuckets` see at most the first 10 and must move to the paged
  operation; the console has (AJ.11): it lists sub-buckets 100 a page, with a filter by
  name and Load more, in a bucket's details and in the lifecycle builder's picker, and
  calls the deprecated listing nowhere.
- Nothing bounds the number, so a caller who may make sub-buckets - or the owner of name
  transformations whose items are many (ADR-0044) - grows the metadata without a limit;
  the threat model holds it as an open question.
- Evidence: `TestThousandsOfSubBuckets` (20 000; `internal/adapters/raftmeta`),
  `TestADenyInSubBucket15000Holds` and `TestAPartialListNeverSkipsASubBucketPolicy`
  (`internal/app`), `TestManySubBucketsAcrossTheCluster` (5 000 in 23 s on four nodes,
  paged on every node, a Deny held) and `TestRollingUpgradeFromSchema10ToSchema11` (from
  the binaries of `bd199f4`, `make test-rolling`) of `test/integration` (PLAN AJ.12).

## Alternatives considered

- **A higher bound** (1 000, 100 000): a schema change like this one, and the next
  catalogue would need another.
- **The limit as a setting**: a setting can differ between nodes and change between the
  proposal and the apply; the rule must be the same on every replica, so it would still
  be decided by the entry - which is this schema change with a knob nobody asked for.
- **The count kept in one document of the bucket**: one record rewritten by every
  creation, a hot spot for a transformation that makes thousands, and a second truth
  beside the records it counts.

## Amended by ADR-0039 (2026-12-15)

The decision above is kept as it was made; this says what changed. The number 0039 kept
by item 7 is used, at entry schema 12. There is still no count, at any depth. The
authorizer reads, instead of the request's one sub-bucket, every registered sub-bucket on
the request's chain - each with `GetSubBucketAccess` as item 2 reads one, outermost
first, stopping at the first that is not registered - and decides levels read at
different moments together only once each older read has been read again and found the
same (`sameChain`), else 503. What a page of sub-buckets told a request (item 4) now
decides only its listings; every other action is decided from what the request read
itself. `listSubBucketPages` gains `parent` (the children of one sub-bucket), and its
summaries gain `path`; the deprecated `listSubBuckets` still answers the first level.
