# ADR-0017: Sub-buckets

- **Status:** accepted; implemented. Amended by ADR-0038 (2026-12-12): the sub-bucket
  actions follow the bucket's when nothing grants or denies them by name. The domain rules, the confined policy and
  the decision from three sources (PLAN C.1, C.1b), the port and the replicated store
  (C.2, S.3), the contract (C.0) and the authorizer, which reads a sub-bucket's policy
  with the bucket's in one consistent read, and search narrowed to sub-buckets (C.3,
  C.3b) exist. The use cases exist and are wired (C.4), and the management API serves
  them (C.6); four nodes are tested, across a change of leader (C.7); the console
  shows, creates, edits and deletes them, and edits a bucket's policy, in the bucket's
  details (C.8, C.8b). Open for Albie: a precondition on `putSubBucket` (`If-None-Match`,
  `If-Match`), so that a change cannot re-create a sub-bucket deleted meanwhile.
  Amended by ADR-0043 (2026-12-14, PLAN Goal AJ): from entry schema 11 a bucket's
  sub-buckets are not counted - no limit; the authorizer reads only the request's
  sub-bucket; lists are paged (`GET /buckets/{bucket}/subbucket-pages`) and
  `listSubBuckets` is deprecated, answering the first 10. Amended by ADR-0039
  (2026-12-15, PLAN Goals AC and AK): from entry schema 12 sub-buckets nest, to a depth
  set for the deployment (see the end of this record)
- **Date:** 2026-10-12
- **Builds on:** ADR-0006 (the single authorizer), ADR-0011 (bucket policies), ADR-0016
  (entry schema 3)

## Context

Albie: "Allow 10 sub buckets per bucket and each bucket must be controlled by
policies." S3 has no such thing; a bucket has keys, and a key may contain slashes.

## Decision

- **A sub-bucket is a named first-level prefix of its bucket**, registered with the
  bucket. Its objects are the keys that begin with its name and a slash. S3 clients
  address them as they always have - `s3://bucket/sub/key` - and nothing in the index
  or on the drives changes: it is a range of keys. No path is derived from it.
- Its name is 1 to 63 lower-case letters, digits and hyphens. No slash: sub-buckets do
  not nest. **At most 10 a bucket**, counted where the entry is applied.
- Objects may still be put at the top level of the bucket, outside every sub-bucket.
  Registering a sub-bucket over keys that exist adopts them. A sub-bucket is deleted
  only when it is empty - of versions, markers and uploads in progress - checked where
  the entry is applied, as for a bucket.
- **Its policy** is written in the language of bucket policies (ADR-0011) and confined:
  resources are the sub-bucket's keys (`arn:aws:s3:::bucket/sub/*`), or the bucket for
  listing; actions are those on objects and listing; it cannot grant
  `s3:BypassGovernanceRetention`, cannot allow anybody anonymous, and cannot deny
  listing - a listing of the whole bucket would still show the keys, so the denial
  would promise what it cannot keep.
- **One decision, three sources.** The single authorizer judges a request with the
  caller's identity policies, the bucket's policy and, when the key (or the prefix of a
  listing) lies in a registered sub-bucket, that sub-bucket's policy: a deny in any
  refuses; an allow in any allows; the bound of an API key still applies after. A
  sub-bucket's policy can grant what the bucket's is silent about, never what it
  denies. Root is bound by none of them, as before.
- **Actions:** `s3:ListSubBuckets`, `s3:PutSubBucket` (create, and set its policy),
  `s3:DeleteSubBucket`, `s3:GetSubBucketPolicy`. Whoever holds `s3:*` holds them. Who
  may list a bucket's sub-buckets sees all; who may not sees those whose keys they may
  list - an empty list when they may list the bucket and there is none to show. A
  listing shows names and ages, never a policy (that needs `s3:GetSubBucketPolicy`).
  Who can see nothing of the bucket - neither its sub-buckets, nor the bucket, nor the
  keys of any sub-bucket - is refused `s3:ListSubBuckets` (403, audited) and is not
  told whether the bucket exists (stricter than the contract's first wording; pending
  Albie, PLAN Decisions 2026-11-13).
- "Each bucket must be controlled by policies" is taken to mean: **a policy can be
  attached to every bucket and every sub-bucket, and edited in the console** (the
  management API gains the endpoints for both). Access is denied by default without
  one; requiring one at creation would refuse S3's `CreateBucket`.
- Stored by commands `subbucket.put` and `subbucket.delete` in `subbuckets/<bucket>/`
  (ADR-0016), not as a kind of bucket configuration: ten policies do not fit one
  document, and the limit and the emptiness must be decided where the entry is applied.

## Consequences

- `s3:PutSubBucket` is worth what `s3:PutBucketPolicy` is, for its prefix.
- A listing of the bucket shows the keys inside sub-buckets to whoever may list the
  bucket, and so does search (which shows what a listing would): a sub-bucket cannot
  hide its keys' names from them, only refuse access to the objects.
- Deleting a sub-bucket does not touch the tag rules of its bucket (ADR-0018): a rule
  confined to it (`sub_bucket`) is a test of the key's prefix, so it keeps applying to
  keys under `<name>/` and to a sub-bucket created later under the same name. Accepted
  (PLAN X.1, 2026-11-14); whoever deletes one changes the rules separately.
- A third source of permissions is a third place to look when asking why something was
  allowed; the decision's log names the source.

## Alternatives

- **Child buckets with names of their own** - breaks S3's naming and virtual-hosted
  addressing, and makes eleven buckets of one.
- **Nothing new: prefixes and policy conditions** - nothing to list, limit or manage,
  and the policy language has no condition on prefixes today.

## Amended by ADR-0039 (2026-12-15)

The decision above is kept as it was made; this says what changed. From metadata level 12
a sub-bucket's name is a path of 1 to 15 segments, each following the rule above
(`bucket.ValidateSubBucketPath`): "no slash, sub-buckets do not nest" no longer holds.
`a/b` is made only inside a registered `a`, and `a` is not deleted while `a/b` exists,
both decided where the entry is applied. How deep sub-buckets may be made is a
deployment setting (1 to 15, default 15; `GET`/`PUT /api/v1/settings/sub-buckets`). A key
is judged by the policy of every registered sub-bucket on its chain, outermost first,
beside the bucket's and the caller's: a Deny in any refuses. A nested sub-bucket's policy
is confined to its own keys, as a first-level one is. Below level 12 everything here is
as before. Tag rules stay on first-level sub-buckets.
