# ADR-0049: A name and target builder, numbered copies and a source tree (entry schema 15)

- **Status:** accepted (2026-12-20, PLAN AS.13; proposed 2026-12-18, PLAN AS.0).
  Implemented by PLAN AS.1 to AS.9: the domain (`internal/domain/bucket/namebuilder.go`,
  `template.go`, `portable.go`, `TransformRule` and documents of version 4), the port of
  numbers (`ports.TransformNumbers`), entry schema 15
  (`internal/adapters/raftmeta/schema15.go`), the use cases (`TransformService.TestDraft`,
  the executor's `prepare`/`finish`, numbering in the delivery worker and Run now, the
  leader's sweep), the contract `/buckets/{bucket}/transformation-rules` and its
  handlers, the wiring, four nodes across a change of leader
  (`TestNumberedTransformationsAcrossTheCluster`) and the rolling upgrade from 0.12.0
  (`TestRollingUpgradeFromSchema14ToSchema15`). The console's builder is PLAN AS.14 (the
  Transformations screen, through `/transformation-rules`; its preview is the draft test). What was decided while
  it was built is written in below. Albie answered open question 96 on 2026-12-18 ("yes
  to stable numbers", item 5); open questions 97 to 101 and 104 keep the defaults below
  until he answers them.
- **Deciders:** Albie (the goal, PLAN Goal AS), Claude (the design).
- **Builds on:** ADR-0006 (the single authorizer), ADR-0023 (the delivery outbox),
  ADR-0039 (nested sub-buckets), ADR-0043 (sub-buckets without a limit), ADR-0044 (name
  transformations), ADR-0045 (a target sub-bucket), ADR-0047 (entry schema 14, a target
  prefix and suffix).
- **Amends:** ADR-0044 items 2, 3, 8, 10 and 11; ADR-0045 item 2; ADR-0047 item 10.

## Context

Albie (2026-12-18): "1. i want to be able to say the last 3 characthers for the obeject
is must be either a sub-bucket or a squunce that can be ignored etc. 2. the first x
characters can be a sub-bucket or the item identifier etc 3. i want tobe bale to select
the root level bucket and then select any sub-buckets beloning tho the root bucket etc.
4. i want to be able to say sub-bucket is the item identifier and any object in the
bucket or sub bucket will be a squency from 1 to number of objects then i want to copy
using that as the name to a shared drive either an nfs or smb shared drive and filder
etc. or if you can think of a way to be able to do what i tried to describe in an easier
way like a object name and target builder - maybe is some sore of python code to define
the transision etc."

What the rules of ADR-0044 to ADR-0047 do today:

- A rule's scope is a free-text `prefix` matched with `HasPrefix`, which already takes
  the keys of nested sub-buckets; nothing can leave them out.
- The pattern is fixed: an item of N characters, a sequence of M digits, an extension.
  Nothing can say "the last 3 characters", ignore a part, or take a sub-bucket from the
  name.
- The copy's name is always `<uuid>.<ext>`; nothing can number copies or name them after
  the item.
- The item is always in the file name; it cannot be the sub-bucket the object is in.

Need 4's shared drive is ADR-0050.

## Decision

1. **The name builder** (`bucket.NameBuilder`, built in AS.1). A rule may have `name`
   instead of `pattern`: 1 to 12 ordered parts (`MaxNameParts`), each a fixed number of
   characters or "the rest" (at most one part), with a class and a role:
   - classes `digits`, `alnum`, `any` - `any` (every character but a control character
     and `/`) only for a part that is ignored;
   - roles `item` (exactly once when the item comes from the name, never when it comes
     from the folder), `sub` (at most 8, `MaxSubParts`: `{sub1}` to `{sub8}`), `seq` (at
     most once, digits, 1 to 9), `ignore`, and `literal` (fixed text of 1 to 16 ASCII
     letters, digits, `_` and `-`, matched as it is written);
   - an item or a sub-bucket is 1 to 63 characters and its letters are lower-cased; an
     ignored part is at most 255 (`MaxRestLength`), and so is the shortest stem the parts
     need;
   - the extension rule of a pattern (`required`, `optional`, `none`), split at the last
     dot as before;
   - `item_from`: `name` (empty means it) or `folder` (item 4).

   Lengths count characters: a name that is not UTF-8 is not matched, and every class
   but `any` is ASCII, so a non-ASCII character can only be in an ignored part. "The
   first N" is a fixed part before the rest and "the last N" a fixed part after it.
   Matching is one linear pass, never a regular expression: the rest's length is the
   stem's less the fixed parts', then each part is cut and checked in order.
   `Match(fileName)` returns `NameMatch{Item, Seq, Subs, Ext, Parts}`; `Parts` - the text
   each part took, as written - is an addition to the plan, for the console's preview and
   for the property that the parts joined are the stem (`FuzzNameBuilder`).
   A legacy pattern is the builder `[{N, class, item}, {M, digits, seq}]` (no sequence
   part when M is 0) with its extension rule (`NamePattern.Builder`);
   `TestPatternAndItsBuilderAgree` holds the two to the same answers over every valid
   pattern (3 780) and generated and mutated names. A rule with a `pattern` keeps it:
   `pattern` gets the tag `omitzero`, so old documents keep their bytes.
2. **The target template** (`bucket.ParseTargetTemplate`, built in AS.2): `target_template`,
   such as `{sub1}/{item}/{item}_{n:4}.{ext}`, below the target bucket and
   `target_sub_bucket`. The grammar is closed:
   - segments joined by `/`: the last is the file name, the others directories -
     sub-buckets made when missing, as AQ's levels; `target_sub_bucket` is still never
     made;
   - placeholders `{item}`, `{seq}` (only with a sequence part), `{sub1}`..`{sub8}` (only
     as many as the sub parts), `{n}`, `{n:W}` (zero-padded to W, 1 to 9), `{uuid}`, and
     `.{ext}` - only at the end of the file name, its dot dropped with it when the name has
     no extension;
   - the text of a directory is `[a-z0-9-]` and cannot begin or end with `-`; that of the
     file name `[A-Za-z0-9._-]`, not beginning or ending with a dot.

   Every bound is checked once, statically, from the builder's lengths (`{n}` counts as
   20 digits, a uint64's): a directory at most 63 bytes, the directories at most 959
   (`MaxSubBucketPathBytes`), the file name at most 255, the key at most 1024
   (`MaxKeyBytes`; the rule adds `target_sub_bucket` in AS.3). So every directory a
   template renders is a sub-bucket name and its file name is portable
   (`bucket.ValidatePortableName`) whatever the match: `FuzzTargetTemplate`.
   Decided while it was built, stricter than the plan:
   - **Uniqueness.** The file name holds `{uuid}`, or `{n}` with `{item}` in the
     template, and the one that makes it unique - and one `{item}` - is **alone between
     separators** (`/`, `_`, `.`, the ends, with literal text beside it allowed). No
     placeholder value holds a separator, so the item and the number can be read back
     from the key: `{item}{n}` with items `a1`/`a` and numbers `1`/`11` would both make
     `a11`, and `{item}-{n}` is ambiguous for a folder's item, which may hold `-`.
     `TestNumberedNamesAreUnique`.
   - **Windows' reserved names.** A file name whose base (before its first dot) could
     render `CON`, `PRN`, `AUX`, `NUL`, `COM0`-`COM9` or `LPT0`-`LPT9` in any case is
     refused (`com{n}`, or `{item}.{n}` for a folder's item); the check runs over the
     template's tokens and those 24 names.
     A directory with text of its own that could render one of them (`con`,
     `lpt{sub1}` with a one-digit sub-bucket) is refused as well (review of AS.0 to
     AS.5, 2026-12-19). A directory that is a placeholder alone is the value's, not the
     template's: a folder's item named `aux` makes a directory `aux`, which S3 holds
     but Windows cannot; it is accepted, and trying a name (Try a name, the draft
     preview) warns of it (`windows_reserved`). The exporter (ADR-0050) judges every
     segment of a key with `ValidatePortablePath`, so such a copy is counted `refused`
     there and never written to a share.

   `DefaultTargetTemplate(prefix, suffix)` is the legacy layout
   `[<prefix>/]{item}[/<suffix>]/{uuid}.{ext}`; `TestDefaultTemplateIsTheLegacyKey`
   proves that it renders `TargetKey` for every valid legacy rule. A template cannot be
   combined with `target_prefix` or `target_suffix` (it covers them).
3. **The scope.** `exclude_nested` (`omitempty`): no `/` may follow the prefix, so a rule
   on `photos/` leaves out `photos/2026/x.jpg`. Decided while it was built (AS.3): with
   the item from the folder it means "directly in the item's folder" - no `/` may follow
   `<prefix><item>/` - since read literally a folder rule would match nothing (an open
   question for Albie, recorded in PLAN.md). The console picks the prefix from a tree
   of the source bucket (`SubBucketTree`), the root meaning the whole bucket. One scope
   per rule (open question 98).
4. **The item from the folder.** `item_from: folder` takes the first sub-bucket below the
   scope (`photos/<item>/...`) as the item, not lower-cased; a key with no such segment,
   or one that is not a sub-bucket name, does not match (open question 97).
5. **Numbering** (Albie, 2026-12-18: stable numbers, open question 96 answered). `{n}` is
   a number per (rule, item), claimed through Raft: a claim is keyed by (rule, source
   key, data ID); the same write always gets the same number, a new write of the key the
   next. Numbers are never reused: a deletion leaves a gap, and an overwrite takes a new
   number. New objects are numbered in outbox (commit) order: the executor is split into
   Prepare, claim and Finish, and a wave claims in row order in one entry; existing
   objects in key order at their first Run now. A bounded sweep (at most 1000 rows an
   entry) removes the rows of removed rules; its apply keeps, beside the rules it names,
   every rule of the bucket's transformations as they stand when it is applied, so a
   sweep proposed before a rule was added - or before a bucket of the name was made
   again - never removes the rows of a rule there is, and no number is given twice
   (review of AS.0 to AS.5, 2026-12-19). The claim's apply checks only its shape (at
   most 100 claims), not the rules. "1 to the number of objects" cannot be kept dense
   without renaming files already exported.
6. **A taken name.** `{n}` names can be predicted. A numbered copy whose key is taken
   counts `already` only when the object there carries the rule's ID, the source's
   version and the copy's ID in its lineage; otherwise it is skipped as `target_taken`
   (open question 100). Decided while it was built (AS.7): a numbered copy carries
   `cactusfs-copy-id`, the UUID the copy would have had (`TransformRule.CopyID`, made from
   the write's data ID, which is never shown), compared in constant time - in a bucket that
   keeps no versions every source version is `null`, and the rule's ID and the version
   alone could be forged by whoever may write to the target. Copies of rules that do not
   number keep their lineage as before.
7. **Document version 4 and entry schema 15.** A rule with `name`, `target_template` or
   `exclude_nested` makes a transformations document of version 4, accepted only at
   metadata level 15 (503 `BelowLevelError` below it); without them documents stay at
   versions 1 to 3, byte for byte. `raftmeta/schema15.go`: `ofSchema15` (a version-4
   document, `transform.numbers.claim`, `transform.numbers.sweep`), `belowLevel15`,
   `checkTransformations` refusing version 4 below 15, the bbolt buckets
   `transformcounters` and `transformnumbers`, a frozen golden. One-way: a cluster that
   reaches 15 cannot go back to 14; copy the metadata first.
8. **The contract.** A new resource `/buckets/{bucket}/transformation-rules` (GET, PUT,
   DELETE, `POST .../test` with a draft rule) carries rules of every version; the old
   `/transformations` keeps its schema - `pattern` stays required there - and answers 409
   for a set of version 4. The console's live preview asks the server with a draft rule,
   so no matching lives in the frontend (open question 99). Built (AS.8): the old GET and
   PUT answer 409 `Conflict` when the stored rules are of version 4 (the PUT, because a
   client of the old form would drop them unseen); its DELETE and test are unchanged. The
   test of the new resource answers `TransformRuleTest`, with `subs`, `number` (0, a
   placeholder), `numbered`, the reason `scope` (a key under the prefix its scope leaves
   out) and the warning `windows_reserved`; a draft is judged by `Validate` but for its
   target, which only a PUT asks about.
9. **What is unchanged:** the single authorizer, the owner as principal, `if_absent`, the
   write path, and the reasons of ADR-0044.
10. **No new event, flag or port of the server** beyond `ports.TransformNumbers`.

## Consequences

- One more Raft entry per wave of numbered copies, and one per page of Run now.
- Number rows grow with source keys (one a key a numbered rule) until a rule is removed
  and swept.
- `{n}` names can be predicted; the lineage check (item 6) keeps a name taken in advance
  from being counted as done.
- Two numbered rules with the same template into the same target can make the same key;
  the second is skipped as `target_taken`, never overwritten.
- `ParseTransformations` and the template grammar run inside the state machine's check,
  so they become part of the replicated format: a later change of the grammar needs a
  document version 5.
- `MaxConfigBytes` (64 KiB) holds fewer rules once they carry builder parts.
- A cluster with a version-4 rule cannot go back to 14.

## Alternatives considered

- **Regular expressions.** Hard to build in a form, and a pattern with back-tracking is a
  way to spend the leader's time (ADR-0044 item 2).
- **Starlark** (`go.starlark.net`, BSD-3-Clause, pseudo-versions only). It has no memory
  bound (`Thread` offers `SetMaxExecutionSteps`, `Cancel` and `OnMaxSteps` only), so one
  step can allocate without limit on the leader; a script stored in a replicated
  document must evaluate alike on every release during a rolling upgrade. Later, if the
  builder cannot express a real need (open question 101).
- **Numbering at run time by key order.** Not stable while objects arrive, and the outbox
  has no snapshot to number against.
- **Dense renumbering.** Renames files already copied or exported.
- **Numbers assigned in the put's apply.** Couples every put to the evaluation of rules.
- **`pattern` made optional in `/api/v1`.** Leaving it out of a response is an `oasdiff`
  ERR; a flagged breaking change needs `/api/v2` and a change of the gate.
- **A list of scopes per rule.** More of the document for what several rules already do.
