# ADR-0034: The list of buckets shows a caller the buckets they may list

- **Status:** accepted (2026-12-09, PLAN Goal R). Built by PLAN R.1 to R.5.
- **Deciders:** Albie (the goal), Claude (the design).

## Context

Albie gave user `citydeep` a policy for one bucket and wanted that user to see only that
bucket. Until now `BucketService.List` asked `s3:ListAllMyBuckets` once and then returned
every bucket: such a user was either refused the whole Buckets screen ("Access denied")
or, given `s3:ListAllMyBuckets`, shown every bucket of the deployment. No policy could
say "see only my buckets".

The search of Goals B, C and D already decided which buckets are a caller's to see:
every bucket they may list (`s3:ListBucket`, the question a listing asks, bucket and
sub-bucket policies included) or list a sub-bucket of, and every bucket for who may list
the buckets.

## Decision

1. The list of buckets is decided as the search decides it, by one piece of code
   (`internal/app/visibility.go`, `bucketVisibility`), used by both: a caller allowed
   `s3:ListAllMyBuckets` sees every bucket, with no decision of any one bucket; anybody
   else sees, in name order, the buckets they may list or list a sub-bucket of.
2. A bucket left out is decided with `Allowed`: not audited, not logged. A caller who may
   see no bucket at all is refused through the gate, once, as before, and the refusal is
   audited (`s3:ListAllMyBuckets`).
3. A caller without credentials is never shown a list: they are refused through the gate,
   audited, as before, whatever a bucket's policy opens to anyone. A bucket policy that
   lets anyone list one bucket opens that bucket, not the names of the buckets (the
   stricter reading of CLAUDE.md §3; AWS does the same). The first review of Goal R found
   that the filter alone would have listed such buckets to anyone.
4. It holds for every way the list is read: the console's Buckets screen and
   `GET /api/v1/buckets` (with and without details) and the S3 `ListBuckets` operation -
   Albie: "this will be for the API and the console". AWS refuses `ListBuckets` without
   `s3:ListAllMyBuckets`; CactusFS answers with the caller's buckets instead. The
   difference is deliberate.
5. An explicit Deny of `s3:ListAllMyBuckets` hides the names of the buckets that are not
   the caller's; it does not hide a bucket the caller may list. The plan of Goal R asked
   for such a Deny to refuse the list; the authorizer's port (`ports.Authorizer`) answers
   allowed or not, and cannot tell an explicit Deny from no grant, and the search treats
   the Deny so already. To keep a user from seeing a bucket, deny them `s3:ListBucket` on
   it. This is looser than the plan asked; Albie decided on 2026-12-10 to keep it - "only
   list buckets allowed" (PLAN, Goal AA).
6. The cost is one decision per bucket on this node for who may not list them all,
   bounded as a search is: the policies of the buckets are walked page by page from this
   node's state, and the decisions are given the time of a call (`MaxSearchTime`); beyond
   it the list fails as unavailable and names no bucket. The sub-buckets it decides by are
   read from this node's state, as the search reads them, never from the leader bucket by
   bucket.

No Raft entry or on-disk format changes, and the answers keep their shapes; the contract's
description of `GET /buckets` says the new rule (and the 503 it may now answer).

## Consequences

- A user given a policy for one bucket (example in the README) sees that bucket in the
  console, the admin API and S3 clients.
- Who may not list every bucket costs a walk of the bucket policies per list; the built-in
  roles that list (`cluster-admin`, `bucket-admin`, `read-write`, `read-only`) do not.
- Tests: `TestListShowsWhatTheCallerMayList` and `TestListOfBucketsIsBoundedInTime`
  (`internal/app`), `TestBucketListShowsTheCallersBuckets` (`test/integration`, four
  nodes, the admin API and aws-sdk-go-v2).
