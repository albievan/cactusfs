# ADR-0038: A sub-bucket follows its bucket

- **Status:** accepted (2026-12-12, PLAN Goal AB). Amends ADR-0017. Amended by ADR-0043
  (2026-12-14, PLAN Goal AJ): the creation of item 5 is still decided where it is
  applied, but in a state of schema 11 without a count; the authorizer reads only the
  request's sub-bucket; lists are paged (`GET /buckets/{bucket}/subbucket-pages`) and
  `listSubBuckets` is deprecated, answering the first 10. What follows the bucket is
  unchanged. Amended by ADR-0039 (2026-12-15, PLAN Goals AC and AK): a nested sub-bucket
  follows its parent as a first-level one follows its bucket (see the end of this
  record).
- **Deciders:** Albie (the goal), Claude (the design).

## Context

Albie: "when I create a sub bucket I cannot view the bucket and this might be because of
the policy; I need the policy to include any sub-buckets under the main bucket the user
has access to have the same access as what the user has for the main bucket." The audit
trail of his deployment showed a user with the built-in role `read-write` refused
`s3:PutSubBucket` on a bucket whose keys they may read, write and delete. Under ADR-0017 a
sub-bucket's keys are already keys of its bucket - who may read and write
`arn:aws:s3:::bucket/*` may read and write `bucket/sub/*` - but the sub-bucket actions
themselves (`s3:ListSubBuckets`, `s3:PutSubBucket`, `s3:DeleteSubBucket`,
`s3:GetSubBucketPolicy`) were granted only by name, and no built-in role but
`cluster-admin` and `bucket-admin` holds them.

## Decision

1. **A sub-bucket follows its bucket.** A request for a sub-bucket that nothing allows -
   refused by the default deny, not by a Deny - is decided as the request on the bucket
   it follows:
   - listing a bucket's sub-buckets follows `s3:ListBucket` on the bucket: who may list
     the bucket sees every sub-bucket of it, as they see every key;
   - making a sub-bucket **without a policy of its own** follows `s3:PutObject` on its
     keys (`arn:aws:s3:::bucket/<name>/`): such a sub-bucket gives nobody anything, its
     keys are decided as they were;
   - removing an empty sub-bucket **that has no policy of its own** follows
     `s3:DeleteObject` on its keys - removing a policy, a Deny in it among others, can
     widen access, so one that has a policy is removed only by `s3:DeleteSubBucket`;
   - reading a sub-bucket's policy follows `s3:GetBucketPolicy` on the bucket.
2. **What a policy says is not followed.** Making a sub-bucket with a policy, and setting
   or removing the policy of one that is there, still need `s3:PutSubBucket`: a
   sub-bucket's policy can give others access, and removing one can widen it.
3. **An explicit Deny holds.** A Deny of a sub-bucket action refuses it whatever the bucket
   allows; so does a Deny of the action it follows.
4. **The single authorizer decides.** The request carries the request it follows
   (`iam.Request.Follows`), set by the use case and never from what a caller sent; the
   authorizer decides the first and, only when nothing allowed it and nothing denied it,
   the second - recording and auditing the request as itself. "Who may do this?" follows
   for listing sub-buckets and reading a policy; making and removing one depend on the
   sub-bucket (its keys, whether it has a policy), and are answered by their own name.
   When a request is allowed by following, the explanation is the followed one's.
5. **What the change depends on is decided where it is applied** (entry schema 8, approved
   by Albie on 2026-12-12): a sub-bucket is created only if the bucket has none of that
   name - every create, by `s3:PutSubBucket` too, so two creations of one name cannot
   both be made (closing the open item of ADR-0017 and Goal U) - and one removed by
   following is removed only if it has no policy. A check before the change could be
   overtaken by an administrator's change of the policy. Schema 8 is refused while a
   member of an older release remains (`TestRollingUpgradeToSchema8`); its entries are
   pinned (`testdata/schema8.golden.txt`).

## Consequences

- `read-write` users, and any user whose policies give them a bucket's keys, can make and
  remove sub-buckets of that bucket and see them all; they still cannot give one a policy.
- A listing of sub-buckets now names every one to whoever may list the bucket, one whose
  stored policy is damaged included: the listing of the bucket named its keys already.
- `s3:PutSubBucket` is still worth what `s3:PutBucketPolicy` is, for its prefix; the
  sub-bucket actions granted by name keep their meaning.

## Amended by ADR-0039 (2026-12-15)

The decision above is kept as it was made; this says what changed. From metadata level 12
sub-buckets nest (ADR-0039), and what follows the bucket follows down the chain: who may
list the keys of `a` (`s3:ListBucket` with the prefix `a/`) sees the sub-buckets inside
`a` (`listSubBucketPages` with `parent=a`); who may write the keys of `a/b` may make `a/b`
without a policy, within the deployment's depth and only inside a registered `a`; who
may delete them may remove an empty `a/b` without a policy, and "empty" includes having
no sub-bucket inside it. Each of these is still decided by the single authorizer, now
with the policy of every registered sub-bucket on the chain, so a Deny in `a` holds for
`a/b`. Creations and removals are still decided where the entry is applied (item 5).
