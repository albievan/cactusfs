# ADR-0052: Removing sub-buckets with what is in them, and the original file name of a copy

- **Status:** accepted (2026-12-20, PLAN Goal AW). **Albie answered its two open
  questions on 2026-12-21 (PLAN Goal AX):** a ticked sub-bucket asks for the password
  (Q120, item 4); `original_filename` is lineage, set without `s3:PutObjectTagging`
  (Q121, item 6).
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0017 and ADR-0038 (sub-buckets, and who may remove one), ADR-0039
  (nested sub-buckets, removed only when empty), ADR-0040 and ADR-0041 (deletions that
  run on the server), ADR-0018 (tags and the bucket's tag rules), ADR-0044 and ADR-0049
  (transformations).

## Context

Albie, 2026-12-20: "add the ability to delete selected or all sub-buckets not just the
objects in the file. When running the transformation I want you to add a tag for each of
the transformed objects, tag name: original_filename, value: the name of the file before
it gets transformed, e.g. CD26980001.webp."

1. The object browser deleted objects only. A sub-bucket was removed one at a time in
   Bucket details › Sub-buckets, and only once it was empty: no object, no version, no
   delete marker, no upload in progress, and no sub-bucket inside it (ADR-0039).
2. A copy carried its source's name in its user metadata (`cactusfs-source-name`),
   which an S3 client reads only with HEAD. It carried the source's tags, nothing more.

## Decision

1. **Removal stays "only when empty".** Nothing new deletes stored data. Deleting a
   sub-bucket is two steps, both on the server:
   - its objects are deleted as before, by a deletion activity with `all` and the
     sub-bucket's prefix (ADR-0040);
   - then `POST /buckets/{bucket}/subbucket-removals` (`paths`, or `all`) removes each
     tree from its deepest sub-buckets up, `app.SubBucketService.RemoveTrees`.

   Each removal is the existing `Delete`: authorized as before (`s3:DeleteSubBucket`, or
   `s3:DeleteObject` on its keys for one without a policy of its own), audited, and
   decided where the change is committed.
2. **What stays is said, not forced.** A sub-bucket that still holds something stays,
   and so does every one above it. The answer names why:
   - `not_empty`;
   - `inner_kept`;
   - `own_policy`;
   - `access_denied`;
   - `not_reached` (the call stopped at 1000 removals and is made again).

   In a bucket that keeps versions, deleting objects leaves versions and delete markers,
   so its sub-buckets stay: versions are never removed for good by this, which keeps the
   ransomware rules of CLAUDE.md §3 as they are.
3. **A refused tree is refused once.** Before a tree is walked, the caller's right to
   remove its root is asked without a record. A caller without it is refused once,
   through `Delete`, and audited once - not once a nested sub-bucket.
   - With `all`, nothing of the bucket is read before the caller is known to may list
     its sub-buckets (as `ListPage` decides it, following `s3:ListBucket`) or remove
     them by `s3:DeleteSubBucket`. Anyone else is refused once, audited, and learns
     neither whether the bucket is there nor how many sub-buckets it has.
   - The first level's names are answered only to a caller who may list them; one who
     may only remove them is told the counts.
   - Nested names are never told, except by the counts.
   - A call is bounded: at most 1000 removals and 10 seconds, within the admin
     listener's 15 s; nothing is listed or authorized once it stops, and the first level
     of `all` is read a page at a time. A tree that cannot be walked after something was
     done is `unavailable`, and the call says what it did.
4. **The console sequences, the server decides.** The console's deletion runs these
   requests one after the other:
   - the ticked keys;
   - every object of each ticked sub-bucket;
   - one removal.

   "Delete all" removes every sub-bucket only when "Remove every sub-bucket too" is
   ticked; it is unticked each time the question opens. "Select all on this page" ticks
   objects only: a sub-bucket, deleted with everything in it, is ticked one at a time,
   and the question says "with everything in it". "Delete selected" with a ticked
   sub-bucket asks for the password first, as "Delete all" does (`POST /session/unlock`,
   judged by the server; Albie, 2026-12-21, Q120); objects alone keep the one
   confirmation. Nothing about what may be removed is decided in the console.
5. **No schema change.** No record or Raft entry changes, so 0.15.0 can be rolled back.
   - The removal is not part of a stored deletion record. A console that is closed
     before the objects are deleted leaves the sub-buckets, empty or not: deleting them
     again removes them.
   - A node of an older release answers 404 to the removal. The console says so; the
     objects are deleted all the same.
6. **Every copy is tagged `original_filename`.** Its value is the source's file name, the
   last segment of its key. It sits beside the source's tags, in place of a tag of the
   same key in any case.
   - A character no S3 tag may hold becomes `_`.
   - The value is cut at 256 characters.
   - `cactusfs-source-name` still holds the exact name.
   - The tag is lineage, as `cactusfs-source-name` is (Albie, 2026-12-21, Q121; 0.15.0
     as built first asked for the right):
     - the rules' owner needs no `s3:PutObjectTagging` on the target for it
       (`PutInput.lineageTag`, set only by the executor); the source's own tags still
       need it;
     - the target bucket's tag rules still apply;
     - a source with 10 tags of its own leaves no room for the 11th, and is not copied
       (`rejected`) - *amended by ADR-0054 (PLAN BS.10): the copy is made without the
       tag; see "Amended by ADR-0054 (PLAN BS.10, BS.11)" below*.
   - Copies made before this release are not tagged after the fact.

## Consequences

- An owner of rules without `s3:PutObjectTagging` on the target still gets copies of
  sources without tags; they carry `original_filename`. A source with tags of its own is
  `access_denied` for that owner, as before.
- Removing a large tree is up to 1000 Raft commits a call. The console repeats the call
  while it removes some, at most 100 times, and stops when the deletion is cancelled.
- "Delete selected" with a ticked sub-bucket asks for the password. The password guards
  against mistakes, not a permission (open question 32): the removal endpoint, called
  with an API key, asks for none, as the deletion "Delete all" starts does not.

## Alternatives considered

- **Deleting the objects and the sub-buckets in one stored deletion.** It would survive
  a closed console. But it needs a new record and a metadata level, which makes the
  release one-way. It can come later, behind its own level.
- **Removing versions with the sub-bucket.** Refused: it would make a sub-bucket's
  deletion a permanent deletion, which no role but those that may delete versions has,
  and which Object Lock forbids.

## Amended by ADR-0054 (proposed 2026-12-24)

ADR-0054 (PLAN Goal BL), proposed, amends item 6: a copy also carries the automatic tags of
its source (`original_filepath`, `original_clientuploadip`, `filetype`) as lineage, without
`s3:PutObjectTagging`, as `original_filename` is carried. They count in the 10, so a source
of an admin upload with 7 tags of its own leaves no room for `original_filename`, and its
copy is `rejected` (superseded: see the two sections below). What is written above is
otherwise unchanged.

## Amended by ADR-0054 (2026-12-24, PLAN Goal BS)

`original_filename` is now also an automatic tag of every upload through the management
API (ADR-0054, "Amendment: original_filename, a fourth automatic tag"). Item 6 changes so:
a source whose `original_filename` is the store's own account (one tag of exactly that
key, the last segment of the source's `original_filepath`) gives the copy that value
unchanged, and nothing is added; every other source is given the file name of its key,
as above, in place of any tag of the key in any case. A copy never holds two values, and
an admin upload with 4 automatic and 6 own tags is copied. A source without the tag and
with 10 of its own is still `rejected` (superseded by BS.10, below). The tag is reserved: no client sets, replaces or
removes it. The lineage value is made by `object.TagValueOf`, the rule of an upload's
name, so it now keeps Unicode spaces such as U+00A0 that it made `_` before.

## Amended by ADR-0054 (PLAN BS.10, BS.11, 2026-12-24)

ADR-0054, "original_filename without a path", items 10 and 11, amend item 6 again:

- **No refusal for the name (BS.10).** A source without `original_filename` whose tags
  already number 10 is copied without the tag, no longer `rejected`; the exact name
  stays in the copy's `cactusfs-source-name`. A value replaced in place takes no room.
- **The trust rule (BS.11).** A source's `original_filename` is the store's own, and the
  copy keeps it, when it is exactly one tag of exactly that key and equals either the
  last segment of the source's `original_filepath` or the file name of the source's key
  (what an admin upload without a path is given, BS.8). A value equal to the key's file
  name is trusted whoever wrote it, since it is what the copy would be given anyway.
  Anything else is replaced, in place of every case variant, by the key's file name.
