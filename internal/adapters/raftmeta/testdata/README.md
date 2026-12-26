# Test data of the metadata store

Golden files and evidence that pin what the replicated state machine writes. A file here
is the bytes some release wrote: a test that fails against one has found that two releases
would disagree, and the answer is in the code or in a new entry schema, not in the file.

## Frozen: the bytes of entry schema 5

`schema5-entries.golden.txt` and `schema5-records.golden.txt` are **frozen from PLAN
8.0.10 on**, the step in which this release announced entry schema 5
(`MetadataVersion = 5`, ADR-0023). From then on members of two releases write and read
the entries and the stored records of schema 5, so neither file may change:

| File | What it pins | SHA-256 |
|---|---|---|
| `schema5-entries.golden.txt` | every command of schema 5, and every old command with what schema 5 lets it carry, as it is logged | `4f4222da822e819a4421f590aefc260141948ef2b86b6303f296a8704e952107` |
| `schema5-records.golden.txt` | every record schema 5 added to the state, and every older record with what schema 5 added to it | `a5a082a02a100b8313b35234594281bc9c00f4a93a27911ab531088c385f6c2d` |

`TestTheEntriesOfSchema5ArePinned` and `TestTheRecordsOfSchema5ArePinned` hold the code to
the files; `TestTheGoldenFilesOfSchema5AreFrozen` holds the files to these sums. A change
that makes any of the three fail needs a schema 6 - an ADR, a migration and an upgrade
test (CLAUDE.md, section 10) - and never a new file or a new sum. The writer
`TestWriteSchema5Golden` (`schema5_golden_gen_test.go`) is kept to show how the files
came to be and must not be run to replace them.

The three `bucket-usage-record*.golden.json` files pin the usage record, which the domain
encodes (`internal/domain/bucket/testdata/`); they are frozen with it.

## Frozen: the bytes of entry schema 6

`schema6.golden.txt` is **frozen from 2026-11-12 on**, when this release announced entry
schema 6 (`MetadataVersion = 6`, ADR-0030). It pins the one command of schema 6,
`node.revoke`, as it is logged, and the record it leaves in `revokednodes`, as it is
stored. SHA-256 `a9f9d10e1f85d9acf5730e64cdf7cce7a92578df3e9a3be81805aad5925cdadf`.
`TestTheEntryOfSchema6IsPinned` and `TestRevokingANode` hold the code to the file;
`TestTheGoldenFileOfSchema6IsFrozen` holds the file to the sum. A change of either needs a
schema 7.

## Evidence of earlier releases

| File | Written by | Held by |
|---|---|---|
| `schema3-release.log.hex`, `schema3-release.state.json` | the code of the release of schema 3, in an export of its commit | `schema3_release_test.go` |
| `schema4-release.sha256`, `schema4-entries.golden.txt` | the code of commit ddbfe43, the last tree without anything of schema 5 | `schema4_release_test.go` |
| `access-record.golden.json`, `bucket-activity-record.golden.json` | pinned when schema 3 and schema 4 were announced | `schema3_test.go`, `schema4_test.go` |

None of these is written again by a later tree: each is what THAT code made.

## Frozen: the bytes of entry schema 10

`schema10.golden.txt` is **frozen from PLAN AG.11 on**, the step in which this release
announced entry schema 10 (`MetadataVersion = 10`, ADR-0041): the five commands of a bulk
deletion that survives its node (`activity.create`, `activity.claim`, `activity.progress`,
`activity.cancel`, `activity.end`), with the record a create carries.
`TestTheEntriesOfSchema10ArePinned` holds the code to it; the writer `TestWriteSchema10Golden`
(`schema10_golden_gen_test.go`) is kept to show how it came to be. Entry schema 9 is
reserved for PLAN Goal AC and never written: every binary refuses an entry of it.

## Frozen: the bytes of entry schema 11

`schema11.golden.txt` is **frozen from PLAN AJ.5 on**, the step in which this release
announced entry schema 11 (`MetadataVersion = 11`, ADR-0043, ADR-0044): a `subbucket.put`
of schema 11 (created without a count), a put `if_absent`, a `bucket.config.put` of the kind
`transformations` (set and removed), an `outbox.ack` of the cursor `t:<bucket>`, and - as
they are stored - the outbox row a put of schema 11 appends for a bucket's transformations
and the cursor they are read by. `TestTheEntriesOfSchema11ArePinned` holds the code to it;
the writer `TestWriteSchema11Golden` (`schema11_golden_gen_test.go`) is kept to show how it
came to be. The files of schemas 8 and 10 are unchanged (`TestTheGoldenFilesOfSchema8And10AreUnchanged`).

## Frozen: the bytes of entry schema 12

`schema12.golden.txt` is **frozen from PLAN AC.4 and AK.3 on**, the steps in which this
release announced entry schema 12 (`MetadataVersion = 12`, ADR-0039, ADR-0045): a
`subbucket.put` whose name is a path, the command `subbucket.settings.put`, a
`bucket.config.put` of the kind `transformations` whose document is of version 2 (a rule
into a sub-bucket), and - as it is stored - the record of the settings of sub-buckets.
`TestTheEntriesOfSchema12ArePinned` holds the code to it and `TestTheGoldenFileOfSchema12IsFrozen`
holds it to its SHA-256; the writer `TestWriteSchema12Golden` (`schema12_golden_gen_test.go`)
is kept to show how it came to be. The files of schemas 8, 10 and 11 are unchanged
(`TestTheGoldenFilesOfSchema8To11AreUnchanged`).

## Frozen: the bytes of entry schema 13

`schema13.golden.txt` is **frozen from PLAN AM.3 on**, the step in which this release
announced entry schema 13 (`MetadataVersion = 13`, ADR-0046): the command
`upload.settings.put`, an `iam.user.put` that makes a user with an upload limit and one
that replaces a user with a limit, and - as they are stored - the record of the settings
of uploads and of a user with a limit. A user without a limit is written and stored as
before: the field `max_upload_bytes` is omitted when it is 0.
`TestTheEntriesOfSchema13ArePinned` holds the code to it and `TestTheGoldenFileOfSchema13IsFrozen`
holds it to its SHA-256; the writer `TestWriteSchema13Golden` (`schema13_golden_gen_test.go`)
is kept to show how it came to be. The files of schemas 7 to 12 are unchanged
(`TestTheGoldenFilesOfSchema12AndBeforeAreUnchanged`).

## Frozen: the bytes of entry schema 14

`schema14.golden.txt` is **frozen from PLAN AP.3 on**, the step in which this release
announced entry schema 14 (`MetadataVersion = 14`, ADR-0047): a `session.put` carrying
`signed_in_at`, a `subbucket.settings.put` without a limit of depth (`max_depth` 0) and a
`subbucket.put` of 16 levels, and - as they are stored - the record of a user's last
sign-in (`usersignins/<name>`) and of the settings without a limit. PLAN Goal AQ added,
before schema 14 was released, a `bucket.config.put` of a transformations document of
version 3 (a rule with `target_prefix` and `target_suffix`) and the document as it is
stored; the file was written again by its writer then, and its SHA-256 moved with it -
once, within the unreleased schema. A `session.put` without a sign-in, settings of 1 to
15, a path of 15 levels or fewer and transformations documents of versions 1 and 2 are
written as before. `TestTheEntriesOfSchema14ArePinned` holds the code to it and
`TestTheGoldenFileOfSchema14IsFrozen` holds it to its SHA-256; the writer
`TestWriteSchema14Golden` (`schema14_golden_gen_test.go`) is kept to show how it came to
be. The files of schemas 7 to 13 are unchanged
(`TestTheGoldenFilesOfSchema13AndBeforeAreUnchanged`).

## Frozen: the bytes of entry schema 15

`schema15.golden.txt` is **frozen from PLAN AS.5 on**, the step in which this release
announced entry schema 15 (`MetadataVersion = 15`, ADR-0049): a `bucket.config.put` of a
transformations document of version 4 (a rule with a name builder taking the item from
the folder, `exclude_nested` and a numbered `target_template`), the commands
`transform.numbers.claim` and `transform.numbers.sweep`, and - as they are stored - the
document, the counters (`transformcounters/<bucket>\x00<rule>\x00<item>`, 8 bytes
big-endian) and the numbers (`transformnumbers/<bucket>\x00<rule>\x00<key>`, JSON with
the data ID, the item and the number) the entries left; the sweep, of a limit of 1, has
removed the counter of the rule it does not keep and left its number. Documents of
versions 1 to 3 are written as before. `TestTheEntriesOfSchema15ArePinned` holds the code
to it and `TestTheGoldenFileOfSchema15IsFrozen` holds it to its SHA-256 (`401d537f…9b04`);
the writer `TestWriteSchema15Golden` (`schema15_golden_gen_test.go`) is kept to show how
it came to be. The files of schemas 7 to 14 are unchanged
(`TestTheGoldenFilesOfSchema14AndBeforeAreUnchanged`).

## Frozen: the bytes of entry schema 16

`schema16.golden.txt` is **frozen from PLAN AT.7 on**, the step in which this release
announced entry schema 16 (`MetadataVersion = 16`, ADR-0051): every command of files
sent by email (`share.settings.put`, `share.code.issue`, `share.code.fail`,
`share.create`, `share.pack`, `share.sent`, `share.failed`, `share.otp.fail`,
`share.claim`, `share.claim.renew`, `share.complete`, `share.revoke` with its audit
record, `share.void`, `share.expire` and `share.purge`), in one log; what each answered
(the code or the share it left, the shares the expiry ended, how many records the purge
removed); and the rows of the buckets `emailsharesettings`, `emailsharecodes` (the
requests, and their rows by user and by time), `emailshares`, `emailsharetokens`,
`emailsharesbysender`, `emailsharesbytime` (live by deadline, and ended) and `emailsharedata` (the
package a live share references) - once before the expiry, while a share lives, and once
after the expiry and the purge. `TestTheEntriesOfSchema16ArePinned` holds the code to it
and `TestTheGoldenFileOfSchema16IsFrozen` holds it to its SHA-256 (`84f47a8b…0489`); the
writer `TestWriteSchema16Golden` (`schema16_golden_gen_test.go`) is kept to show how it
came to be. The files of schemas 7 to 15 are unchanged
(`TestTheGoldenFilesOfSchema15AndBeforeAreUnchanged`).

## Frozen: the bytes of entry schema 17

`schema17.golden.txt` is **frozen from PLAN AY.8 on**, the step in which this release
announced entry schema 17 (`MetadataVersion = 17`, ADR-0053): an `iam.user.put` that
creates a user with sharing limits of their own (`max_share_bytes`,
`max_shares_per_day`) and one that replaces it (`if_match`, `keep_password`); a
`share.settings.put` with `if_none` and the sweeper's audit record that keeps the
defaults of sharing while none are stored, and one that keeps nothing over stored
settings; what each answered (`kept`); and the stored user and settings. A user without
sharing limits, and settings an administrator puts, are written as before.
`TestTheEntriesOfSchema17ArePinned` holds the code to it and
`TestTheGoldenFileOfSchema17IsFrozen` holds it to its SHA-256 (`aa3f245e…552e`); the
writer `TestWriteSchema17Golden` (`schema17_golden_gen_test.go`) is kept to show how it
came to be. The files of schemas 7 to 16 are unchanged
(`TestTheGoldenFilesOfSchema16AndBeforeAreUnchanged`).

## Frozen: the bytes of entry schema 18

`schema18.golden.txt` is **frozen from PLAN BN.2 on**, the step in which this release
announced entry schema 18 (`MetadataVersion = 18`, ADR-0056 and ADR-0057, one rise): a
`target.put` of a webhook whose `buckets` list a sub-bucket (`photos/2026`) beside a
bucket (`logs`); an `outbox.ack` that carries a delivery `report` (`node`, `mode`, and per
item `seq`, `attempts`, `class` and `status`, the last two left out when empty), and the
same acknowledgement made again; what each answered; and the stored target and the one
audit record of `notification:Delivered` the first acknowledgement appended - its
details hold the origin of the endpoint and whether a path is set, never the path, the
subject or a secret; the second appended nothing. A put outside the sub-bucket is given
no row. A target of whole buckets and an acknowledgement without a report are written as
before. `TestTheEntriesOfSchema18ArePinned` holds the code to it and
`TestTheGoldenFileOfSchema18IsFrozen` holds it to its SHA-256 (`844af0b3…4de1`); the
writer `TestWriteSchema18Golden` (`schema18_golden_gen_test.go`) is kept to show how it
came to be. The files of schemas 7 to 17 are unchanged
(`TestTheGoldenFilesOfSchema17AndBeforeAreUnchanged`).

## Frozen: the bytes of entry schema 19

`schema19.golden.txt` is **frozen from PLAN BQ.5 on**, the step in which this release
announced entry schema 19 (`MetadataVersion = 19`, ADR-0058, one rise). It holds one entry
of each of the twenty-two commands of backups and restores, in the life of two runs and two
restores: two `backupdest.put` (a data and a configuration destination, each with its
`repo_id` and `slot`) and, after the sweep, a third that connects the configuration
destination (another `slot`, so the put takes the sweep fence under `@connect` for
`SweepLease` + `SweepMargin`), a `backupplan.put`, a second that names its buckets out of order (the
apply sorts them), a `backupdest.put` of an s3 destination with its `ca_pem`, a `backup.start` that runs and is cut at its own index, a
`backup.claim` by the holder, two `backup.progress` (into the data phase, then to the
seal), a `backup.complete` with both manifest hashes, a `backup.verified`, a second
`backup.start`, its `backup.cancel` while it runs and the `backup.fail` that ends it as
cancelled, two `backup.imported` - the data part of a backup another deployment made, then its configuration part,
which completes it - a faithful `restore.start` into an empty bucket that keeps versions, its
`restore.claim`, a `version.restore` written as it was (version ID, sequence and time),
a `restore.progress` and a `restore.end`, a `restore.start` of the current versions and
its `restore.cancel`, a `backup.pruned` by hand (which leaves a tombstone at each of the
run's destinations), a `backup.tombstones_cleared` at the data destination, a
`backupplan.delete` and a `backupdest.delete` (between them a `backupdest.sweep` and
`backupdest.unsweep`). Every command carries the `node` that proposed it. Then what each
answered, and the stored records of the buckets of schema 19 (`backupdest`, `backupplans`,
`backupruns`, `backupholds`, `backupheld`, `restores`, `restoringbuckets`,
`backuptombstones`) and of the
objects and versions. A destination of kind s3 keeps its secret only sealed; none is in
the file. `TestTheEntriesOfSchema19ArePinned` holds the code to it and
`TestTheGoldenFileOfSchema19IsFrozen` holds it to its SHA-256 (`99089865…6a520c`, pinned
again five times before release: when the review of BQ.16-BQ.19 added the fence of a
sweep - see ADR-0058, "As built"; it was `d1503883…27fe` - when the review of BQ.21 added
the tombstones of forgotten backups; it was `5a8bdf88…3c27e2` - when its second review
added the slot a destination's deployment wrote (`slot`, one writer per repository); it
was `edb637a6…e1a00a` - when BQ.21a pinned the put of a connect and the fence it
takes; it was `33c8605a…eb69c1` - and when BQ.28b added `backup.imported`, a destination's
`ca_pem` and a plan put with its buckets out of order; it was `e353cd5e…91e4b8`); the
writer `TestWriteSchema19Golden` (`schema19_golden_gen_test.go`) is kept to show how it
came to be. The files of schemas 7 to 18 are unchanged
(`TestTheGoldenFilesOfSchema18AndBeforeAreUnchanged`).

## Frozen: the bytes of entry schema 20

`schema20.golden.txt` is **frozen from PLAN BR.6 on**, the step in which this release
announced entry schema 20 (`MetadataVersion = 20`, ADR-0059, one rise). It holds the one
command of request throttling twice: a `throttle.settings.put` of a first document based
on revision 0 - enabled, mode `divided`, a user default and an entry of each of the five
scopes (a user, an access key, an address range, a bucket and a sub-bucket), the queues
on - with its audit record, then a second based on revision 1 - mode `per_node`, the
queues off, one entry - without one. The command carries the revision it was based on
(`base`); the apply decides the CAS, so every replica refuses a stale put alike, and
stores the document at `base + 1`. Then what each answered, the stored document (bucket
`throttle`, key `settings`) and the audit record. `TestTheEntriesOfSchema20ArePinned`
holds the code to it and `TestTheGoldenFileOfSchema20IsFrozen` holds it to its SHA-256
(`6c65f96f…f3510c`); the writer `TestWriteSchema20Golden` (`schema20_golden_gen_test.go`)
is kept to show how it came to be. The files of schemas 7 to 19 are unchanged
(`TestTheGoldenFilesOfSchema19AndBeforeAreUnchanged`).
