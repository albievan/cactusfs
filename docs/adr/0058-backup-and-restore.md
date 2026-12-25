# ADR-0058: Backup and restore (entry schema 19)

- **Status:** proposed (2026-12-24, PLAN BQ.0; Goal BQ). The domain of BQ.2 to BQ.4 is
  written (`internal/domain/backup`, `internal/domain/backup/repo`); nothing else is
  built. The choices below are defaults until Albie answers open questions 149b, 149c
  and 150 to 166 of the threat model; question 149 he decided on 2026-12-24
  (configuration is backed up, to a separate destination). To be accepted as built at
  PLAN BQ.30.
- **Deciders:** Albie (the goal, the configuration backups), Claude (the design).
- **Builds on:** ADR-0002 (encryption: `object.Stream`, envelope keys through the KMS),
  ADR-0003 (Raft and bbolt), ADR-0013 (lifecycle), ADR-0023 (outbound connections, the
  egress guard), ADR-0040 and ADR-0041 (activities; claims, epochs, leases and the
  fence), ADR-0050 (named places on a node, `os.Root`), ADR-0006 (IAM, the audit trail).
- **Amends:** ADR-0003 (data held for a backup is referenced: garbage collection and
  `discardData` keep what an open backup's cut names; see its "Amended by ADR-0058").
- **Entry schema 19, one-way once a destination is stored.** After entry schema 18 (PLAN
  Goals BN and BO). Deploy only at Albie's word, with a copy of the metadata taken
  first. Release 0.23.0. No new Go dependency.

## Context

Albie, 2026-12-24: "Add API-first backup and restore functionality under Settings →
Platform. The feature must let an authorized user: Back up all data stored in S3. Choose
and configure the destination for backup files. Run backups manually and schedule them
to run automatically. Restore data to a selected point in time. Review suitable
approaches, including incremental backups and snapshots, then choose the design that
best meets the requirements for backup speed, storage efficiency, reliability, and
point-in-time recovery. The initial backup may take longer; subsequent backups should
avoid copying unchanged data where the chosen approach allows. Implement the
functionality through APIs first, then build the Settings → Platform interface on those
APIs. Include the necessary configuration, status, error reporting, and restore
controls."

And, the same day: "the backup must also backup all configurations e.g. transformations,
tags, policies, users, groups, roles etc to a seperate location also defined in the
settings".

What exists today:

1. Objects are encrypted per version under a data key wrapped by the KMS (ADR-0002),
   erasure-coded across drives (ADR-0004), and visible only once committed through Raft
   (ADR-0003). Their data is stored under generated data IDs; garbage collection removes
   data no committed version references.
2. Versioning and Object Lock (ADR-0011) protect against deletion inside one deployment;
   replication (ADR-0026) copies changes to another site, deletes included.
3. The README documents an offline backup: stop the node, copy the metadata directory and
   the drives, keep the KMS key. It restores only onto the same topology and keys, and
   only as a whole.
4. There is no way to recover from the loss of a deployment's KMS key, of a whole site
   with its replica, or from an administrator (or an attacker holding `admin:*`) who
   deletes buckets that do not keep versions.

## Alternatives

Scored 1 (poor) to 5 (good) against Albie's criteria and `CLAUDE.md`.

| | Backup speed | Storage efficiency | Reliability | Point in time | Restore elsewhere | Fit with CLAUDE.md |
|---|---|---|---|---|---|---|
| (a) Logical, incremental-forever, content-addressed | 4: unchanged versions are not read again | 5: chunks deduplicated across all backups | 5: self-contained, verifiable, encrypted under its own keys | 4: every backup's cut | 5: any topology, any KMS, partial | 5: S3 semantics, no new service, pure Go |
| (b) Physical shards/drives plus Raft snapshots | 3: copies every shard file that changed, parity included | 2: parity copied too; no dedup | 3: needs the same drive layout, format version and KMS key | 2: one per snapshot, whole deployment only | 1: same topology and keys only; no partial restore | 3: ties backups to the on-disk format of ADR-0001 |
| (c) Replication plus versioning | 5: continuous | 3: a second full deployment | 2: a delete or a ransomware write propagates; one KMS mistake loses both | 2: as far as versions are kept; no cut across buckets | 3: a whole second site | 4: exists (ADR-0026), but is not a backup |
| (d) Full plus incrementals plus a change log | 3: a full backup now and then reads everything again | 3: fulls repeat what did not change | 3: a restore needs the full and every incremental since | 5: to any instant the log covers | 4: yes | 3: a second pipeline beside Raft's applied entries |

**Chosen: (a)** as the core. (b) stays the documented offline method for a whole node.
(c) is complementary, not a backup. (d)'s change log is deferred: a more frequent
schedule gives finer points in time at little cost, because an unchanged version costs
one catalogue entry and no read (question 152).

## Decision

1. **Scope of a data backup.** Every bucket, or the buckets a plan names; every version
   and delete marker; per version its metadata, tags, Object Lock retention and legal
   hold, ETag and times; each bucket's configuration (versioning, Object Lock, policy,
   CORS, tagging, tag rules and catalogue, quota, sub-bucket registry, lifecycle,
   transformations, notification and replication configuration). A version encrypted
   with a customer key (SSE-C) cannot be read without that key: it is skipped and
   counted under the class `sse_c` (question 150).

2. **Configuration backups (Albie, 2026-12-24; question 149 decided).** A plan has two
   destinations: `data_destination` (item 1) and a **separate** `config_destination`
   - its own repository, its own key slots and recovery key, never the same repository
   as the data's (`backup.SameRepository` refuses one directory, or one endpoint and
   bucket with one prefix within the other; the same endpoint under another prefix only
   if Albie allows it). The configuration backup is taken at the same cut, as
   configuration documents (`repo.ConfigDocument`, item 4) in four sections:
   - `buckets`: every bucket's configuration, as in item 1;
   - `iam`: users, groups, memberships, roles, policies, role and policy attachments,
     API key records;
   - `targets`: targets without their secrets;
   - `settings`: uploads, sharing, sub-buckets, mail settings without the password,
     the update source, throttling once built (ADR-0059);
   - and the audit trail's newest sequence and head hash in the manifest
     (`AuditSequence`, `AuditHead`): the trail itself is not copied (question 149c).

   **Secrets, stricter reading:** password hashes (Argon2id) are included - sealed again
   under the configuration repository's keys, never in the clear - so that restored
   users can sign in; this is flagged in the threat model. API key secrets, target
   secrets, the mail password, signing keys and root credentials are **not** included:
   a restore brings API key records back disabled, marked "secret must be reissued",
   and targets need their secrets typed again (question 149b). A plan may back up
   configuration only, on its own schedule (`Plan.DataDestination` empty).

3. **The cut and the hold.** `backup.start` is a Raft entry; its index is the cut and its
   leader time the backup's point in time. Its apply opens a data hold: while a run's
   hold is open, a removal of a version moves its data ID and parts into `backupheld`,
   which `IsDataReferenced` honours, so garbage collection and `discardData` keep what
   the cut names. The runner copies the bbolt state at that index (`tx.WriteTo` into
   `<meta>/backup-cut-<id>.db`, mode 0600, removed after phase 1 and swept at boot) and
   reads the catalogue and the configuration from the copy. Uploads in flight are not
   in the cut. A hold lives at most 24 h (`backup.MaxHold`) counted from the run's first
   cut (`StartedAt`), which a re-cut does not move; a run past it fails `hold_expired`
   and the hold is released (`backup.ExpireRun`). A run another node takes over in the
   catalogue phase is re-cut at the claim's entry (the old cut's copy is on the node
   that lost it); a node taking its own run back keeps its cut, and the boot sweep keeps
   the cut copies of the runs the node holds. One backup runs at a
   time in a cluster; others queue and take their cut when promoted
   (`backup.StartRun`, `NextQueued`, `Promote`).

4. **Repository format v1** (`internal/domain/backup/repo`). Below the destination's
   prefix or directory:

   ```
   cactusfs-backup-v1/
     repo.json                      header and key slots (JSON)
     chunks/<2 hex>/<64 hex>        object data, 8 MiB chunks
     pages/<2 hex>/<64 hex>         catalogue pages
     lists/<2 hex>/<64 hex>         chunk lists of versions over 32 GiB
     configs/<2 hex>/<64 hex>       configuration documents
     manifests/<32 hex>             one per backup, named by its run
   ```

   Every name is hex the repository chose; no object key, bucket name or path given to
   the API becomes one (`repo.ParseName` refuses anything else, and a sweep leaves it).
   - **Keys.** A random 32-byte master key per repository; HKDF-SHA256 (`crypto/hkdf`,
     salt the repository ID) derives one key per use: `chunk`, `page`, `list`,
     `config`, `manifest` (encryption of each class), `mac` (manifests and the header),
     `dedup` (chunk IDs) and `index` (page, list and document IDs; page boundaries).
     `repo.Keys` prints as `[redacted]` through `fmt` and `log/slog`.
   - **Sealed objects.** `"CFSB" | format | class | salt (32) | nonce prefix (4) |
     segment size | plaintext size | object.Stream`. The object's key is HKDF of its
     class's key with the random salt, so a key seals one object and a nonce never
     repeats. The associated data is the format label, the repository ID, the object's
     ID and the whole header (class included): an object moved to another name,
     repository or class, resized, truncated or reordered does not open. Configuration
     documents are their own class, so a document is never opened as a page.
   - **Chunks.** Fixed 8 MiB (`repo.ChunkSize`); ID = HMAC-SHA256(dedup key, plaintext);
     uploaded only if absent. A version of more than 4096 chunks names chunk lists.
   - **Catalogue.** One entry per bucket (its configuration) and per version, in
     (bucket, key) order, canonically encoded. Pages have **content-defined boundaries**:
     a page may end after an entry whose HMAC under the index key falls below
     2^32/256, with at least 16 and at most 4096 entries and 4 MiB, so a change rewrites
     its own page and at most the next; page ID = HMAC of the plaintext, so an unchanged
     page is not uploaded again.
   - **Manifest.** Repository, purpose, run, sequence, previous manifest's hash, cut and
     its time, plan, scope, page or document references (each with size and SHA-256 of
     its sealed bytes), counts, the audit head of a configuration backup; then an HMAC
     under the MAC key; sealed under the object ID SHA-256("…manifest " + run ID). Its
     hash (SHA-256 of the sealed bytes) is committed through Raft by `backup.complete`
     and named by the next manifest: a chain (`repo.VerifyChain`).
   - Golden vectors pin the bytes (`repo/testdata/format-v1.golden.json`); a change of
     any of them is format 2, with an ADR and a migration.

5. **Key slots.** `repo.json` holds the master key in slots (AES-256-GCM, the associated
   data naming the slot's kind and the repository): a **deployment slot** under a data
   key from `KMS.GenerateDataKey` with the associated data
   `cactusfs-backup-repo:<repo-id>` (wrapped key and KMS key ID kept), and a **recovery
   slot** under HKDF of a 32-byte recovery key with a random salt. The recovery key is
   shown once (`CFSRK1-` and base32 groups with a checksum that catches a typo) and never
   stored. A fresh deployment, or one that lost its KMS key, connects with it and adds a
   deployment slot of its own. Losing both loses the backups (question 151). No change to
   `ports.KMS`.

6. **Integrity and verification.** A chunk reference carries the sealed size and SHA-256;
   every segment is authenticated; every manifest has an HMAC and names its
   predecessor's hash; the newest hash is in Raft. `quick` verification checks the chain
   and the presence and size of every object; `full` downloads, hashes, decrypts and
   recomputes every ID. A restore always verifies; an object that fails is never written
   (`corrupt`; the restore ends `partial`). Retention leaves gaps in the chain, which are
   reported, and told apart from loss by the deployment's prune records.

7. **Destinations** (at most 16, `backup.Destination`). `s3`: any S3-compatible endpoint,
   https only, path-style, normalised by `backup.CheckEndpoint` (no user, query, fragment
   or path); reached through the egress client (no redirect, no proxy, TLS verified,
   private addresses only with `--egress-allow`, question 157); SigV4 with a secret
   sealed through the KMS (`backup.SecretAAD`). `filesystem`: a **named** directory
   declared on nodes (`--backup-dir name=/path`); the API names the directory, never a
   path (question 153); eligible nodes are those that declare it and find the
   repository's marker; written through `os.Root`, atomically, never overwritten. Both
   are air-gap safe. A test writes, reads, lists and deletes a probe and reports
   capabilities. Each destination has a purpose, `data` or `config`.

8. **Object Lock at the destination.** An `s3` destination may put governance or
   compliance retention of L days on everything it writes; a seal extends the retention
   of reused chunks; pruning skips what is locked. A filesystem destination makes its
   files read-only (0444) and is **not** ransomware-proof.

9. **Retention and pruning** (`backup.Retention.Select`). Per plan `keep_last`,
   `keep_daily`, `keep_weekly`, `keep_monthly` (in the plan's zone) and `min_age`;
   all counts zero keeps everything. Never pruned: the newest successful backup, one in
   use by a restore or verification, one younger than `min_age`. `Select` depends on
   the zone's rules, so it is the proposer's (the prune service on the leader), which
   sends the IDs it chose in `backup.pruned`; apply checks them with
   `Retention.CheckPrune`, which reads no zone database (successful, not the newest,
   not in use, not younger than `min_age`). A manifest is removed
   (Raft first, then the destination), then a mark-and-sweep removes unreferenced
   objects older than a 1 h grace; one prune or backup per repository at a time; no
   reference counts in Raft.

10. **Scheduling** (`backup.Schedule`). Plans (at most 16) with a 5-field cron expression
    (ranges, lists, steps, month and day names) and an IANA zone (default UTC; `Local`
    refused). A wall time the clock skips runs when it jumps; one it shows twice runs
    once, the first time; `Next` is strictly increasing.
    - **Zones never decide in apply.** `time.LoadLocation` reads `$ZONEINFO` and the
      host's zone database before any embedded copy, so members could disagree on a
      zone's rules. The rules applied in Raft (`Plan.Validate`, `AdmitPlan`) read the
      cron fields in UTC only (`ParseCron`) and the zone as an opaque, bounded name
      (`ValidZoneName`); whether the zone exists is checked where the plan is proposed
      (`Plan.CheckZone`), and next runs are computed by the leader, which proposes
      `backup.start` with the slot's time; apply only refuses a (plan, slot time)
      already taken (`ErrSlotTaken`), so a leader change never starts it twice; missed
      slots coalesce into one run. `cmd/cactusfs` will import `time/tzdata` (PLAN BQ.21)
      so that a host without a zone database can propose; nothing imports it today.
    - **At least 5 minutes between two backups** (`Schedule.MinGap`,
      `backup.MinScheduleGap`): the shortest gap between the minutes a day matches,
      and from the last of a day to the first of the next, as if every day matched.
      Residual: on the day a zone's clock is put forward, two slots on either side of
      the jump may come closer by the shift.

11. **Throughput.** A run is a service activity that yields to the governor
    (`Governor.Yield`), with a per-plan `rate_mib` (0 is no limit) and `concurrency`
    (1 to 16, default 4) (question 162). The holder checkpoints every 5 s or 1000
    versions through Raft; any node resumes after the 60 s lease; a holder whose last
    checkpoint was sent 30 s ago begins nothing new (`backup.MayProceed`); a run
    claimed in the catalogue phase starts it again at a new cut, reusing uploaded pages.

12. **Restores** (`backup.RestoreRequest`, `backup.Restore`). Durable, under a claim,
    lease and checkpoints as runs. A request names a backup or a time T (the newest
    successful backup with its cut at or before T; the API says which, `ResolveAt`),
    buckets and prefixes, target buckets, a mode, a conflict policy, and may be a dry run.
    - **Faithful** (the disaster-recovery path): only into a new or empty bucket
      (`ErrTargetNotEmpty`, question 159); versions, markers, IDs, times, ETags, order
      and locks as they were, through `version.restore` into a bucket in state
      `restoring`, which refuses every other write.
    - **Current state**: into an existing bucket, the newest non-marker version of each
      key at T written as a new version; conflicts `skip` (default), `new-version` or
      `fail`. Never deletes, never writes a marker, never touches a locked version.
    - Locks are dropped only with `object_lock: drop`, audited; a source with Object Lock
      into a target without it is refused otherwise. Compliance retention is restored as
      it was (question 160).
    - Configuration comes back with lifecycle, transformations, notifications and
      replication **disabled** (question 161). Every write goes through the normal write
      path: encrypted under the deployment's KMS, erasure-coded, committed through Raft.
    - **Configuration restore** is its own kind (`kind: config`, sections `buckets`,
      `iam`, `targets`, `settings`): its dry run lists every change; IAM restore never
      removes the restoring caller's own access and never restores the default `admin`
      user over an existing one; each entity restored is an audit record. Restored API
      key records are disabled until reissued.

13. **IAM.** Actions `admin:ListBackupDestinations`, `GetBackupDestination`,
    `PutBackupDestination`, `DeleteBackupDestination`, `TestBackupDestination`,
    `ConnectBackupRepository`, `ListBackupPlans`, `GetBackupPlan`, `PutBackupPlan`,
    `DeleteBackupPlan`, `StartBackup`, `CancelBackup`, `ListBackups`, `GetBackup`,
    `BrowseBackup`, `VerifyBackup`, `DeleteBackup`, `StartRestore`, `CancelRestore`,
    `ListRestores`, `GetRestore`, on resources `backup-destination/<name>`,
    `backup-plan/<name>`, `backup/<id>`, `restore/<id>`. `cluster-admin` holds all;
    `auditor` the `Get*` and `List*` only - `BrowseBackup` begins with neither, so an
    auditor sees plans, runs and destinations but not contents (question 164);
    `bucket-admin` none (question 154). A restore also needs the initiator's own s3
    rights on each target, checked again every 5 s. `DeleteBackup` asks for the
    password, and is refused while the backup is locked (question 155).

14. **Status, events, audit, metrics.** Runs and restores show state, phase, counts,
    bytes read, uploaded and reused, and a failure class
    (`destination_unreachable`, `auth`, `tls`, `quota`, `locked`, `hold_expired`, `kms`,
    `corrupt`, `sse_c`, `cancelled`, `repository`, `forbidden`, `internal`), never an
    error's text. Events `cactusfs.backup.{started,completed,failed,verified,pruned}.v1`
    and `cactusfs.restore.{started,completed,failed}.v1` derived from applied entries.
    Audit records of every change of a destination or plan, start, cancel, verify,
    delete, connect, recovery-key issue and restore. Metrics `cactusfs_backup_*` without
    bucket, key, plan or destination labels; alert `CactusFSBackupStale`.

15. **Entry schema 19 and the state.** Entries `backupdest.put/delete`,
    `backupplan.put/delete`, `backup.start/claim/progress/complete/fail/cancel/verified/
    pruned`, `restore.start/claim/progress/end/cancel`, `version.restore`. bbolt buckets
    `backupdest`, `backupplans`, `backupruns`, `backupholds`, `backupheld`, `restores`,
    and the bucket state `restoring`. Every decision is made in apply by the rules of
    `internal/domain/backup` on the leader's time; nothing in apply reads a clock, a key
    or the destination.
    - **What apply holds a `version.restore` to** (review of 2026-12-25): the restore
      holds the bucket restoring and the proposer holds the restore; the bucket keeps
      versions (`Enabled`) and is no replica, at `restore.start` and at every version;
      the key is among what the restore selects (`RestoreRequest.Selects`); the sequence
      is 1 to `object.MaxReplicaSeq`, as a replica's; a version that carries Object Lock
      is refused when the restore drops it (`LockDrop`), and into a bucket without Object
      Lock; and the bucket's quota is held to, as for the copy of a replica (ADR-0024):
      a restore that would take the bucket past it is refused version by version, and
      the restore ends `partial`.
    - A cancel of a run or a restore that ended is refused (`ErrEnded`, 409) and audits
      nothing; a second cancel once the holder's lease has lapsed ends it. A plan is not
      removed while a run of it has not ended, nor a destination while a run writes to it
      or a restore reads from it (`ErrInUse`, 409). A copy of a cut is never waited for in
      apply: a dropped copy removes itself when it ends.

16. **CLI.** `cactusfs backup ...` - API-client commands for destinations, plans, runs
    and restores - and offline `inspect` and `verify --offline` that read a repository
    with a recovery key file. A plaintext `cactusfs backup extract` is not in Goal BQ
    (question 166).

## Consequences

- The first backup reads and uploads everything; later ones read only versions whose
  (data ID, size, ETag) the previous backup does not hold, and upload only chunks and
  pages that are absent. A second backup of unchanged data uploads no chunk.
- Backups are restorable on any topology and after losing the deployment's KMS key, with
  the recovery key. Losing both the KMS key and the recovery key loses the backups.
- The destination learns sizes and which chunks are equal, never contents or names
  (question 158; the alternative is padding).
- Deduplication confirms files: the dedup key is the repository's, so a user who can
  write to a backed-up bucket and list the destination can upload a guessed file and
  see whether the next backup uploads a new chunk - if not, the same 8 MiB of plaintext
  is already there, possibly in another tenant's bucket (a file under 8 MiB is one
  chunk, so the whole file is confirmed). Default: accepted, since listing the
  destination needs its credentials; the alternative is a dedup key per bucket or per
  owner, which loses deduplication across them (question 158).
- An open hold keeps data the deployment would otherwise free, at most 24 h.
- Restoring configuration brings back password hashes, so restored users sign in with
  the passwords they had: a holder of a configuration backup and its key can attempt
  offline guessing against Argon2id.
- Point in time is per backup: finer recovery needs a more frequent schedule.

## Rolling upgrade 18 -> 19

- Nothing of backups is proposed below metadata level 19: every change of backups is
  refused with 503 (`ports.BelowLevelError`, which wraps `domain.ErrUnavailable` - a
  definite refusal, nothing changed) until every member applies 19, as for schemas 10 to
  18 (the level rule of ADR-0041); the reads answer as a deployment without backups. A
  member of 18 cannot apply a schema-19 entry; the first entry of schema 19 - a stored
  destination, or any put once the cluster is at level 19, which is written in the
  cluster's schema - makes the state schema 19, which the release of 18 refuses -
  one-way, hence a copy of the metadata first and Albie's word.
- The hold changes `IsDataReferenced` only while a hold is open, so garbage collection
  of a member of 18 is never asked to keep what it cannot see.
- `TestRollingUpgradeFromSchema18ToSchema19` with the binaries of the release before.

## Tests

- Domain (BQ.2 to BQ.4, written): table tests of destinations, plans, schedules, runs,
  restores and retention; `FuzzParseSchedule` (strictly increasing, every slot a match
  or a jump, nothing skipped); DST cases (London, Lord Howe); properties: the newest
  success, one in use and one younger than `min_age` never pruned, `Select`
  idempotent and monotone, a stale epoch or holder refused; repository: golden vectors,
  `FuzzManifest`, `FuzzCataloguePage`, `FuzzKeySlot`, encode/decode identity, any
  flipped byte, truncation, extension or swapped segment refused, a forged page or
  document refused, the same contents giving the same page IDs, one change rewriting at
  most two pages.
- raftmeta: equal hashes on three members; slot dedupe across a leader change; the hold
  property (the cut copy equals the state at the index); GC keeps held data.
- App: a second unchanged backup uploads 0 chunks; a resumed run gives the same manifest;
  `TestBackupThenRestoreEqualsStateAtT`; a restore that meets a corrupt chunk writes
  nothing of it.
- Integration and chaos (BQ.28, BQ.29): a second CactusFS with versioning and Object Lock
  as destination; PITR into a new bucket; DR into a fresh node with the recovery key;
  IAM and transformations restored into a fresh deployment; the leader killed in phases
  1 and 2; a destination down; a corrupt chunk; a node killed mid-restore.

## Open questions (threat model 149b, 149c, 150 to 166)

149. *(Decided by Albie, 2026-12-24.)* Configuration is backed up, to a separate
     destination (item 2).
149b. Secrets in configuration backups: password hashes in, every other secret out?
149c. The audit trail is not copied, only its head - or copy it too?
150. SSE-C versions skipped?
151. The recovery key mandatory, or may a deployment rely on its KMS alone?
152. Point in time = each backup's cut; change log deferred?
153. Filesystem destinations only by directories named on the nodes?
154. Who may restore: `cluster-admin` with their own s3 rights; `bucket-admin` none?
155. Deleting a backup asks the password, refused while locked?
156. A hold lives at most 24 h?
157. Private destination addresses need `--egress-allow`?
158. Sizes and equality of chunks visible to the destination, and the confirmation of a
     guessed file through deduplication: accepted, or pad, or a dedup key per bucket or
     owner?
159. A faithful restore into a non-empty bucket refused?
160. Compliance retention restored as is, or as governance?
161. Lifecycle, transformations, notifications and replication restored disabled?
162. Throughput defaults (concurrency 4, no rate limit)?
163. Release order: schema 19 after BN and BO?
164. `auditor` sees plans, runs and destinations, not contents?
165. Schedules in UTC unless a zone is set?
166. A plaintext `cactusfs backup extract` left out of Goal BQ?
