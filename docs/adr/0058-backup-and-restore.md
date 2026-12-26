# ADR-0058: Backup and restore (entry schema 19)

- **Status:** accepted, as built (2026-12-26, PLAN BQ.30; proposed 2026-12-24, PLAN
  BQ.0; built in BQ.1 to BQ.29). Release 0.23.0. The items below describe what is built,
  with the review fixes folded in where they belong; "As built" below gathers what
  changed from the proposal. Question 149 Albie decided on 2026-12-24 (configuration is
  backed up, to a separate destination); the others - 149b, 149c and 150 to 166b of the
  threat model, listed at the end - stand at the defaults built until he answers them.
- **Deciders:** Albie (the goal, the configuration backups), Claude (the design).
- **Builds on:** ADR-0002 (encryption: `object.Stream`, envelope keys through the KMS),
  ADR-0003 (Raft and bbolt), ADR-0013 (lifecycle), ADR-0023 (outbound connections, the
  egress guard), ADR-0040 and ADR-0041 (activities; claims, epochs, leases and the
  fence), ADR-0050 (named places on a node, `os.Root`), ADR-0006 (IAM, the audit trail).
- **Amends:** ADR-0003 (data held for a backup is referenced: garbage collection and
  `discardData` keep what an open backup's cut names; see its "Amended by ADR-0058").
- **Entry schema 19, one-way from the first schema-19 entry written once every member is
  at level 19** - a destination stored, or any upload, completed multipart upload or
  sub-bucket made, which from level 19 is written in schema 19 whether or not backups
  are ever used. After entry schema 18 (PLAN Goals BN and BO). Deploy only at Albie's word, with a copy of the metadata taken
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
   `<meta>/backup-cut-<id>.db`, mode 0600, removed after phase 2 and swept at boot) and
   reads the catalogue and the configuration from the copy. Uploads in flight are not
   in the cut. A hold lives at most 24 h (`backup.MaxHold`) counted from the run's first
   cut (`StartedAt`), which a re-cut does not move; a run past it fails `hold_expired`
   and the hold is released (`backup.ExpireRun`). A run another node takes over in the
   catalogue phase is re-cut at the claim's entry (the old cut's copy is on the node
   that lost it); a node taking its own run back keeps its cut, and the boot sweep keeps
   the cut copies of the runs the node holds. One backup runs at a
   time in a cluster; others queue and take their cut when promoted
   (`backup.StartRun`, `NextQueued`, `Promote`).
   *Amended (PLAN BQ.15, 2026-12-25):* the copy is kept through the data phase
   (`backup.Run.KeepsCut`): phase 2 reads the records of the versions it uploads, and of
   their parts (`ports.BackupCut.Parts`), from it, since a version removed after the cut
   leaves the index while the hold keeps only its data. A claim by another node in the
   data phase therefore re-cuts too; what the run uploaded is found in the repository and
   not uploaded again. No on-disk format changes: the copy is node-local. What
   `backup.claim` does when applied changed (a claim by another node re-cuts in the
   catalogue *or* data phase, `backup.ClaimRun`); schema 19 is unreleased, so no
   released state machine applies it otherwise. Residuals: a late takeover reads the
   data again under a new cut while `MaxHold` still counts from the first cut, so it may
   end `hold_expired`; and the full bbolt copy stays on the holder's disk through the
   data phase (removed at the seal, swept at boot).
   *Amended (review of BQ.13-BQ.15, 2026-12-25):* the configuration backup reads
   everything from the copy - buckets, users, API keys, groups, roles, policies, targets
   and the audit head (`ports.BackupCut.Config`) - so it is the state at the cut, as the
   manifest's `Cut` says. Its documents are explicit JSON documents of schema 1, not the
   domain types. Its manifest is written at the seal from what phase 1 left under the
   run's cut, so a run cut again never seals the documents of its old cut.
   *Hold expiry in a quiet cluster (PLAN BQ.16):* expiry is applied before every schema
   19 command, so the leader's scheduler proposes, at most once an hour and only when a
   run is past `MaxHold`, a `backup.claim` at an epoch no run reaches: apply expires the
   hold, then refuses the claim. No entry of its own.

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
     probes/<2 hex>/<64 hex>        what a test of the destination writes (random,
                                    never sealed; a sweep removes one a lock kept)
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
   - **Content sealing (PLAN BQ.13, 2026-12-25).** Chunks, pages, chunk lists and
     configuration documents are sealed deterministically: the salt and nonce prefix are
     HKDF-SHA256 of the class key with the object's ID. `Keys.SealContent(class,
     plaintext)` computes the ID itself (`Keys.ContentID`: the HMAC of the plaintext
     under the dedup key for a chunk, the index key otherwise) and is the only exported
     sealer of these classes; a caller never passes an ID (review of BQ.13-BQ.15). The
     sealers taking entropy from the caller remain, unexported, for the golden vectors
     and tests. The same plaintext seals to the same bytes on any node and in any
     backup, so a resumed run, or a Ref computed without an upload, names exactly what is
     stored, and a write-once destination never holds two sealings of one object. A key
     still seals one ID, and an ID is an HMAC of its plaintext, so no nonce repeats under a
     key for different plaintext. Manifests and the run's own objects (draft index, done
     pages, the configuration documents' list), whose IDs are HMACs of labels and not of
     their plaintexts, are sealed with random entropy through `Keys.Seal`, never
     `SealContent`. An object found already present must be of the Ref's sealed size or
     the write fails `corrupt`.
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
   *As built (PLAN BQ.13, 2026-12-25):* connecting replaces `repo.json` through
   `BackupRepository.ReplaceHeader`, the one object of a repository ever replaced,
   atomically. A destination with versions keeps the earlier header; one without depends
   on that write alone (residual). A deployment that connects writes its own deployment
   slot in place of the one there: the first deployment then connects again with the
   recovery key. A destination defined at a place that holds a repository is kept
   unconnected until it is connected.
   *Import (PLAN BQ.28b, 2026-12-26):* connecting gives a fresh deployment the
   repository's keys but no record of its backups, so `POST /restores` could name none.
   `POST /backup/destinations/{name}/import` (`admin:ImportBackups`, `Idempotency-Key`)
   reads every manifest of the connected repository with its keys (AEAD and MAC),
   follows the chain to each by the hashes the manifests name and checks it
   (`repo.VerifyChain`); one that fails is reported `corrupt` and not registered. Each
   other is registered through the schema 19 entry `backup.imported`
   (`backup.ImportRun`), carrying its audit record: one part (data or configuration)
   of a run of trigger `import`, succeeded, held by no one, with the manifest's plan
   name, cut, cut time and counts, its destination, repository and manifest hash;
   apply takes its values from the entry alone and sets `created_at` to the entry's
   time. Idempotent by run ID: an ID that is known is refused (`ErrKnown`), except the
   other part of a backup imported before (same plan and cut), which completes it; an
   ID tombstoned at the destination is refused (`ErrTombstoned`) - it is being removed.
   The destination must be connected to the repository the entry names. Imported
   backups are listed, verified and restored as any other. Their cut indexes are the
   other deployment's and order nothing here (`Run.Chained`): no backup of this
   deployment names one as its predecessor (`PreviousManifest`, the engine's chain),
   and the verification of an imported backup follows its chain by hash among the
   imported backups of the repository, as an offline verification does. A deployment
   that backs up into the repository after a connect starts its own chain, as it did
   before import existed. An imported backup is no plan's, whatever its plan's name
   (review of BQ.28b): no retention prunes it - the pruner leaves it out of a plan's
   candidates and apply refuses it in a plan's prune, so every member decides alike -
   not even a plan of the same name made after the DR, and it makes no plan fresh
   (`FreshnessOf`). It is kept until deleted by hand, with the password. `ImportRun`
   refuses a cut after the entry's time and an end before the cut. One import is
   bounded (it runs in one request, holding the destination's lock, and the
   manifest names are anyone's who can write there): at most 10000 manifests and
   1 GiB of them read (sealed lengths, as read), 250000 names still to read listed;
   known backups and tombstoned IDs are sorted out by their names as they are
   listed, without a read and without being kept, so an import repeated continues
   past them; the rest are read oldest first, so that predecessors come first, and of
   each only what a chain and a run need is kept (not its pages or documents). The
   chains are checked in one pass, each manifest against the one it names. A
   manifest whose predecessor is a backup registered before - the newest of an
   earlier import - has that predecessor read again as soon as it opens; when the
   bound leaves no read for it, the manifest is left for the next import, so the link
   between two imports is always checked. The result says `truncated`, with counts
   and at most 1000 IDs per kind. Residuals: junk under manifest names - which anyone
   who can write to the destination can plant, without the key - is reported corrupt
   each time it is read, as nothing records it, so enough of it, listed oldest, stalls
   imports until an operator removes it (a cursor or a record of corrupt names may
   come after the release); and the s3 destination's listing (`backups3` List) pages
   through every name under the repository's prefix, those not the repository's
   included, without a bound of its own. No event is published for an import
   (the AsyncAPI document is unchanged): registering history changes nothing a
   consumer acts on.

6. **Integrity and verification.** A chunk reference carries the sealed size and SHA-256;
   every segment is authenticated; every manifest has an HMAC and names its
   predecessor's hash; the newest hash is in Raft. `quick` verification checks the chain
   and the presence and size of every object; `full` downloads, hashes, decrypts and
   recomputes every ID. A restore always verifies; an object that fails is never written
   (`corrupt`; the restore ends `partial`). Retention leaves gaps in the chain, which are
   reported, and told apart from loss by the deployment's prune records.
   Residual (review of BQ.13-BQ.15): a backup reuses a chunk the previous backup names,
   or one the local chunk cache says the repository holds, without asking the
   destination for it; a chunk lost at the destination is found by `quick`
   verification, not by the next backup. A content object a backup finds already
   present is checked by its sealed size only.
   *The sweep is fenced* (review of BQ.16-BQ.19, BLOCKER 1, 2026-12-25): a sweep removes
   what no manifest names, so a run that started while it ran - its drafts named by no
   manifest yet - or a node whose chunk cache remembers a chunk it removed would leave a
   backup naming what is gone. A sweep therefore holds a fence on the destination's
   record through Raft (`backupdest.sweep`, `backup.Sweep`): it begins only when no run
   into the repository is queued or running, no run into it starts while the fence is
   held (`ErrSweeping`, 409), and each sweep raises the repository's **sweep epoch**.
   Every node's chunk cache is keyed by (repository, epoch) - an entry of an older
   epoch is not believed and is dropped - so a sweep makes every node ask the
   destination again. The fence has a lease of 15 minutes, is renewed as the sweep
   goes (each renewal checks again that no run writes), and the sweep stops deleting a
   minute before it could lapse; it is let go (`backupdest.unsweep`) and the node's own
   cache forgotten on every exit once anything was removed. The sweep is the system's
   own work, never a caller's (unexported).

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
   - *Wiring as built (PLAN BQ.21):* `--backup-dir` / `CACTUSFS_BACKUP_DIR` (repeatable,
     `name=/path`, scope node) is parsed by `backupfs.ParseDirs` at start. A
     filesystem destination is defined at a node that declares its directory - its
     repository is made there; elsewhere the definition is refused (400) and says so.
     Tests and listings of contents at a node that does not declare it ask the other
     members over node RPC, in the order of their IDs, the first that answers with
     anything but unreachable or "an older release" being the answer. An s3
     destination is reached through an egress client of its own per destination
     (`--egress-allow`, system roots, no redirect, response bodies up to
     `backups3.MaxObjectBytes`), made again when the destination changes. The chunk
     cache is `backup-chunks.db` in the metadata directory (node-local, rebuildable,
     no setting). Every outbound port of backups - the store, the opener of
     repositories, each repository, the chunk cache, the other nodes - goes through a
     telemetry decorator. A backup directory may not be a drive or the metadata
     directory, nor inside or around one, and one directory may not be declared under
     two names, or inside another's: two repositories in one place would each sweep
     the other (paths compared as written, cleaned; links are not seen through). The
     opener of repositories opens nothing once the node closed it.

8. **Object Lock at the destination.** An `s3` destination may put governance or
   compliance retention of L days on everything it writes; a seal extends the retention
   of reused chunks; pruning skips what is locked. A filesystem destination makes its
   files read-only (0444) and is **not** ransomware-proof.
   - **Certificates (PLAN BQ.28b, 2026-12-26).** An `s3` destination may name the
     certificates its endpoint's own must chain to (`ca_pem`), as a target does:
     parsed by `delivery.CheckCA` when it is defined, its framing checked where the
     entry is applied (`delivery.CheckCAFraming`), kept in the destination record
     (schema 19, the fifth re-pin) and given to that destination's egress client as its
     only roots. Absent, the system's roots are used. A filesystem destination names
     none. Certificates are public; no key is part of a destination.
   - **Write-once, as built (BQ.10-BQ.11, re-review 2026-12-25).** *s3:* `Put` asks
     HEAD first and leaves a present object as it is (giving it the destination's
     retention if it has none, which heals a stream whose retention did not take);
     otherwise a body of up to 16 MiB is sent whole with `If-None-Match: *`,
     `x-amz-checksum-sha256` and the retention headers, and a 412 means another
     writer won. An endpoint that answers 501 to `If-None-Match` (this product's own
     S3 API among them) is remembered and written to without it: two writers of one
     content-addressed name write the same bytes, so the race only rewrites equal
     bytes - but on a versioned bucket it can leave a second, equal version. A body
     over 16 MiB is streamed with signed chunks and carries no `If-None-Match` unless
     the endpoint is known to take it; its retention is put after it
     (`PutObjectRetention`), so for a moment it is unretained, and if that fails
     `Put` reports `(true, err)` (the port's comment) and the retry heals it.
     **AWS residual:** a bucket with a default retention requires `Content-MD5` or an
     `x-amz-checksum-*` header on every PUT; streamed bodies carry neither (chunks,
     8 MiB sealed, are always sent whole; a manifest or a catalogue object can exceed
     16 MiB), so a destination over such a bucket refuses those until streams carry a
     trailing checksum (`x-amz-trailer`), an open item of BQ.11. `Delete` removes every version newest first, a delete marker by
     its version ID included; a 403 for a version under a retention or a legal hold
     is `ErrObjectLocked`. *filesystem:* a temporary file (`O_EXCL`, 0600) is written
     and fsynced, then hard-linked to its name, which fails if the name exists; where
     the filesystem has no hard links, it is renamed only if the name is still free
     (a check then a rename: two writers of one name race, but write equal bytes).
     The file is made 0444 and the directory fsynced; a `Put` that finds the name
     present makes it 0444 and syncs the directory again, healing an earlier `Put`
     that failed after the link.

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
   *Forgotten manifests (review of BQ.21, 2026-12-25):* a deletion or prune that stops
   after Raft forgot a backup would leave its manifest, keeping what it names for ever. So
   the entry that forgets a backup leaves a **tombstone** in Raft at each destination the
   run wrote to (`backup.Tombstone`: destination, repository, run). Only a manifest a
   tombstone names is ever removed as forgotten: the sweep, under its fence and before it
   marks, deletes the manifests its destination's tombstones name and clears each
   tombstone once its manifest is gone or absent, or names a repository the destination
   is no longer connected to; a manifest still retained keeps its tombstone. Every node's
   scheduler takes the tombstones up every 5 minutes (`BackupPruner.RemoveForgotten`):
   a manifest gone is cleared, a retained one is looked at, one that may go has its
   destination swept. A manifest no tombstone names is never removed as forgotten. A
   `backup.start` that forgets unsuccessful runs older than `keep_unsuccessful` leaves
   their tombstones too (a run may write its manifest and end before it completes), and
   refuses a run ID still tombstoned at either destination. A backup being verified on
   the node that prunes is not pruned; one verified on another node is not known to the
   pruner (residual: the store keeps no verifications in flight).
   *One writer per repository (second review of BQ.21, 2026-12-25):* the fence of a sweep
   and the runs in flight live in each deployment's own Raft, so a deployment cannot see
   another's: its sweep would delete what the other's run has uploaded and no manifest
   names yet. So **one deployment writes to a repository at a time: the one whose
   deployment slot the header holds** (item 5). Each destination remembers the
   fingerprint of the slot its deployment wrote when it created or connected the
   repository (`Destination.Slot`, `repo.Slot.Fingerprint`: a new data key and nonce
   each time, so a slot written again differs even under the same KMS key). The
   deployment reads the header and compares at the start of a run (both repositories),
   again before it writes the manifests, when it looks whether forgotten backups are
   due (`forgottenDue`: nothing is due, at debug level, without a sweep), at the start
   of a sweep, before each page of deletes it lists, and at each renewal of the sweep's
   fence (every half lease). A deployment whose slot was replaced - another connected
   with the recovery key - is **restore-only**: its runs fail with class `repository`
   (`backup.ErrNotWriter`), its sweeps - the scheduled ones in the background included -
   are skipped and logged, and it still reads, verifies and restores; connecting again
   with the recovery key takes the slot back, and the other deployment becomes
   restore-only.
   *The quiet period after a connect:* a sweep of the losing deployment that is already
   deleting stops only at its next page or renewal, at the latest when its fence would
   have ended - and meanwhile the new holder could reuse, through create-if-absent, an
   old chunk that sweep has not marked, which the sweep then deletes. So the put that
   writes a new slot (`backup.TakeOver`, in the same entry) also takes the destination's
   sweep fence for `SweepLease` + `SweepMargin` under the holder `@connect` (no node's
   ID: `cluster.ValidateNodeID` refuses it) and a new epoch (every node forgets the
   chunks it remembers): no backup of the new holder starts (`CheckNotSwept`) and no
   sweep of it begins (`BeginSweep`) until any sweep of the other deployment must have
   stopped. **Clock assumption:** the losing sweep stops deleting `SweepMargin` before
   its own fence ends by its own clock, and the quiet period is measured by the new
   holder's leader clock; the two deployments' clocks must agree within `SweepMargin`
   (1 minute), as the nodes of one deployment must. Clocks further apart can let the
   new holder write while the other's sweep still deletes. A put that
   keeps the slot keeps the fence; a destination's first put takes none. A put that
   makes a repository at a destination already recorded unconnected also takes it
   (the store cannot tell it from a connect): a quiet period on the safe side.
   Residual: within one page the losing sweep deletes until its next check (at most a
   page of objects, all older than the 1 h grace and unmarked when it marked); the
   new holder writes nothing during the quiet period, so it cannot have reused them.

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
      slots coalesce into one run. `cmd/cactusfs` imports `time/tzdata` (PLAN BQ.21) so
      that a host without a zone database can propose.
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
    - *As built (PLAN BQ.18, BQ.19, 2026-12-25):* a faithful restore numbers the
      versions it brings back below 2^40 in catalogue order (`version.restore` keeps
      their IDs and order); a current-state restore checkpoints after each key it writes,
      so a takeover never writes a key twice, except one written in the instant between
      its commit and that checkpoint. The executor asks again every 5 s whether the
      initiator may still `s3:PutObject` each target (root, or a user as they are now; a
      user removed or disabled ends it `forbidden`); a user who asked with an API key is
      judged by the user's policies, not the key's bound (residual: the record names the
      user, not the key). A key the target has under `conflict: fail` ends the restore
      `failed`, class `forbidden` (no class of its own). Configuration restore is
      reported by its dry run only; starting one answers `ErrNotSupported` until it is
      built. (Superseded below: the rights by key, the API key and configuration
      restore.)
    - *Amended by the review of BQ.16-BQ.19 (2026-12-25):*
      - **Rights, key by key** (BLOCKER 2, MAJOR 2). A data restore copies what a bucket
        held into another, so its initiator needs what a copy would: `s3:ListBucket` on
        each source bucket (asked at the start and again every 5 s), and, for each key,
        `s3:GetObject` on the source key and `s3:PutObject` on the target key - plus
        `s3:PutObjectRetention` / `s3:PutObjectLegalHold` when a lock that is present is
        kept, and `s3:PutObjectTagging` when tags are present. A key denied is not
        written and is counted (`denied`, which makes the restore `partial`); the dry run
        counts the keys denied per selection; a restore of which no key may be written is
        refused at its start. The source buckets are named by the backup and need not
        exist here: their rights are judged on their names (the stricter reading -
        open question 166b).
      - **A missing target is created** (MAJOR 1) by the restore, in both modes, as its
        caller - `s3:CreateBucket`, and `s3:PutBucketVersioning` without Object Lock -
        keeping versions and with Object Lock as the backed-up bucket had it; the
        creation is audited as the caller's. Created before `restore.start`; a restore
        refused after it leaves the empty bucket.
      - **The claim holds through a long object** (BLOCKER 3): before each chunk is
        read, the claim is renewed when due (`restore.progress` with the cursor it has);
        a current-state commit is fenced by the claim where it is applied (`object.put`
        carries `restore_fence` {restore, node, epoch}, schema 19, refused unless the
        node holds the restore at that epoch, not kept), and made only where the key is
        still absent (`if_absent`) unless the policy is `new-version`; a key written into
        the target between the look and the commit is a conflict, not overwritten.
      - **An initiator who asked with an API key is held by that key** (MAJOR 3): the
        restore records the key's ID (`initiator_key`, schema 19); each time the rights
        are asked the key is found again - revoked, expired or another user's ends the
        restore `forbidden` - and its inline policy bounds the principal. This closes the
        residual above.
      - The cursor moves past a key once it is finished (`key + "\x00"`), so a takeover
        does not write it again; only repository errors (missing, not verifying, wrong
        key, shorter than the catalogue said) count as `corrupt` - a target, a key of the
        KMS or a destination removed ends the restore instead; a verification of a backup
        whose destination was removed is `destination_unreachable`, not `corrupt`.
    - *Configuration restore as built (2026-12-25):* run by the restore executor under a
      claim, as data restores are; its dry run and its run make the same plan.
      - It **only creates**: an entity the deployment has (a user, group, role, policy,
        target or bucket of that name) is left as it is (`exists`, counted as a
        conflict). So it never removes or changes the caller's access, and never
        restores the default `admin` over an existing one.
      - The caller must be allowed every creation it would make - the admin action of
        each IAM entity and target, `s3:CreateBucket` and the actions of each bucket
        setting - before anything is written: one denied ends it `failed`, `forbidden`,
        with nothing written. Each entity created is an audit record of the caller with
        the restore, the backup and what was changed.
      - Order: policies, roles, groups, users, keys, targets, buckets. Users come back
        with their password hashes (question 149b's reading: hashes in).
      - **API keys are held back** (`secret_not_kept`): their secrets are not in a
        backup, and a key record has no disabled state to restore them in without a
        schema change - stricter than "disabled until reissued"; the owner issues new
        keys. **Targets that need a secret** (a secret, a signing key or a sealed path -
        `needs_secret` in the document) are held back for the same reason.
      - A bucket comes back with its versioning, Object Lock and default retention,
        quota, tags, CORS, policy and the rest of its configuration; its lifecycle,
        transformation and replication rules **disabled** (question 161); its
        notification configuration is held back (it has no switch, and its targets'
        secrets are absent); a replica's source is not restored, so the bucket is
        writable.
      - The `settings` section is not backed up yet, so there is nothing to restore
        (open, BQ.23).
      - A restore taken over plans again: what an earlier holder created now exists.
      - *As built after the review of BQ.20 (2026-12-25):* every entity is judged by the
        checks of the use case that makes one, shared with it - `checkNewUser`
        (address, upload and sharing limits) and `narrowsSignIn` with `IAMService`;
        `iam.ParsePolicy`; `checkTargetName`, `delivery.CheckCA`, `CheckEndpoint`,
        `Target.Validate` with `TargetService`; `bucketPolicyDetails`,
        `retentionDetails`, `tagRulesDetails` and the parsers of each bucket setting
        with `BucketService` - and one they would refuse is held back (`invalid`).
        A target sent the audit trail asks `admin:GetAuditLog` as well as
        `admin:PutTarget`, as `TargetService.Put` does; it is created only if absent
        (`PutTargetIf`). Every webhook is held back (`secret_not_kept`): it always has
        a signing key. A target scoped to a sub-bucket is held back
        (`sub_bucket_scope`). Each change is audited as its use case audits it - the
        bucket right after it is made, then one record per setting (versioning,
        default retention, each configuration document with what its use case
        records, `open_to_anyone` of a policy included) - with the restore, the
        backup, the entity and what was changed. **ADR-0014 holds:** the default
        console user `admin`, absent from the deployment, is held back
        (`default_admin`) whatever its password in the backup - it is never made
        again; any other user whose hash verifies as the default password comes back
        without a password (`default_password`), and so does every hash when no hasher
        is wired. A principal narrowed by an inline policy restores no user with a
        password hash or an email address: such a user is held back
        (`bounded_sign_in`) and the refusal audited, as `IAMService.boundedPassword`
        refuses it. The restore checkpoints after each entity, renewing its claim and
        stopping when it was asked to.
      - *As built after the review of BQ.21 (2026-12-25):* an entity a restore creates
        is made **now** - users, groups, roles, policies, targets and buckets take the
        executor's clock as their time of creation, and the time they had is in the
        record (`backed_up_created_at`). A user removed and restored is therefore not
        the user who was (`UserCreatedAt`): her activities and the transformations she
        owned do not come back to life. Restored transformation rules are owned by
        the initiator and set now. A bucket is made, then its versioning, default
        retention and quota, then its documents (tag rules before tags, kept by them).
        A replication document whose target is neither in the deployment nor created
        by the restore is held back at plan time
        (`rules_disabled_replication_held_back`): the store would refuse it after the
        bucket is made. Before a bucket is made its name is checkpointed as the
        restore's cursor, `created` once the restore made it, then
        `created/01-versioning`, `created/02-retention`, `created/03-quota` and
        `created/NN-<kind>` as each setting is set (the names sort in the order they
        are taken), and `settled` once all are or the attempt ended. A restore taken up
        again resumes only the bucket of a cursor at `created` or one of its steps that
        exists, was made by the initiator and not before the restore began (a bucket
        removed and made again by hand with an earlier time is not the restore's). It
        takes only the steps after the last one recorded, and of those only what the
        bucket still lacks, read just before each - versioning while it keeps none, a
        default retention and a quota while it has none, a document of a kind it has
        none of (audited `changed=resumed`): a setting set before the stop and changed
        or removed since stays as it is, and a bucket the restore did not make, or
        finished, is never touched. Residuals: between that read and the set, someone
        else's change of the same setting is overwritten; a bucket made again by the
        initiator after the restore began, before it was taken up, is taken for the
        restore's; a bucket's time of creation is the clock of the node that made it,
        the restore's start the leader's, so a node whose clock is behind the leader's
        can leave a bucket the restore made looking older than the restore, and it is
        left unfinished rather than taken up (the safe side). Buckets are made in the order of
        their names. A quota is checked (`bucket.ValidateQuota`) when planned.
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
    *As built (PLAN BQ.20, 2026-12-25):* the password is that of the console session
    the deletion is asked from, judged by the use case as an upgrade's is; an API key,
    the root key included, has no password to type and deletes no backup. The answer
    kept for a repeat of a destination's definition is kept without `recovery_key`,
    and a test of a destination is never answered from a kept answer. A test, or a
    listing of what a backup holds, at a directory this node does not declare is
    made by a node that declares it, over node RPC (`TestBackupDestination`,
    `BrowseBackup`): the node asked authorizes and audits, the one that answers
    authorizes nothing. The fifth wrong password ends the session that asked and
    clears its cookie, as for an unlock. A deletion forgets the backup through Raft
    before it answers; removing its manifests and sweeping the repository is left to
    the background of the node, stopped and waited for when the node stops. A node
    verifies at most 4 backups in the background at a time; one more is refused
    (429). A restore asks `s3:DeleteObject`, not `s3:PutObject`, for a delete marker it
    writes.

14. **Status, events, audit, metrics.** Runs and restores show state, phase, counts,
    bytes read, uploaded and reused, and a failure class
    (`destination_unreachable`, `auth`, `tls`, `quota`, `locked`, `hold_expired`, `kms`,
    `corrupt`, `sse_c`, `cancelled`, `repository`, `forbidden`, `internal`), never an
    error's text. Events `cactusfs.backup.{started,completed,failed,verified,pruned}.v1`
    and `cactusfs.restore.{started,completed,failed}.v1` derived from applied entries.
    Audit records of every change of a destination or plan, start, cancel, verify,
    delete, connect, recovery-key issue and restore. Metrics `cactusfs_backup_*` without
    bucket, key, plan or destination labels; alert `CactusFSBackupStale`.
    - *As built (PLAN BQ.27):* `CactusFSBackupStale` fires when a plan with a schedule has
      had no backup succeed for more than 26 hours (`for: 15m`), from
      `cactusfs_backup_stalest_plan_last_success_timestamp_seconds`: of each enabled plan
      with a schedule the cut of its newest successful backup, or its creation when none
      has, and the earliest of those - one failing plan is not hidden by another that
      succeeds (review of BQ.27). `cactusfs_backup_plans_scheduled` counts those plans.
      Each node computes them from its copy of the metadata (`backup.FreshnessOf`), at
      most every 30 seconds. 26 hours fits a daily schedule; an operator with weekly
      plans raises it in the copy of the rules. A reading that fails is logged (at most
      every ten minutes) and makes `cactusfs_backup_freshness_known` 0;
      `CactusFSBackupFreshnessUnknown` fires when no node of a job can say for 30 minutes,
      so the alert cannot go quiet while the metadata is unreadable (review of BQ.23-27).
      A re-enabled plan counts from its last success: a plan that has not backed up for
      long is stale.
      The chart mounts `backup.dirs` (a shared RWX claim, or a claim per node) at
      `/var/lib/cactusfs/backup/<name>` and adds `backup.egressTo` to the NetworkPolicy;
      compose shares one volume `backup` as the directory `shared` - a plain volume; an
      NFS or SMB share behind it is opt-in, `compose.backup-share.yaml` (review of
      BQ.27: empty driver options could make a rootless engine try a mount).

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
    - *Added by the review of BQ.16-BQ.19 (2026-12-25), before any release wrote
      schema 19:* `backupdest.sweep` / `backupdest.unsweep` (the fence of a sweep, kept
      as `sweep_epoch`, `sweep_holder`, `sweep_until` on the destination's record; a put
      of the destination keeps them); `object.put` may carry `restore_fence` (written as
      schema 19); a restore records `initiator_key`; restore counts gain `denied`; a
      plan records `last_slot`, set by the `backup.start` of a scheduled run and kept by
      a put, and a scheduled slot no newer is refused (`ErrSlotTaken`) even when its run
      was forgotten.
    - A cancel of a run or a restore that ended is refused (`ErrEnded`, 409) and audits
      nothing; a second cancel once the holder's lease has lapsed ends it. A plan is not
      removed while a run of it has not ended, nor a destination while a run writes to it
      or a restore reads from it (`ErrInUse`, 409). A copy of a cut is never waited for in
      apply: a dropped copy removes itself when it ends.

16. **CLI.** `cactusfs backup ...` - API-client commands for destinations, plans, runs
    and restores - and offline `inspect` and `verify --offline` that read a repository
    with a recovery key file. A plaintext `cactusfs backup extract` is not in Goal BQ
    (question 166).
    *As built (PLAN BQ.22):*
    - `cactusfs backup destinations|plans|runs|restores <action>` makes the request the
      API defines and prints its JSON. The API key is `CACTUSFS_CLI_ACCESS_KEY_ID` and a
      secret file, never a flag value. The client speaks https with TLS 1.3 only (the
      admin API speaks it), or http to loopback only. It uses no proxy and follows no
      redirect, so the bearer goes nowhere else. A change carries a random or given
      `Idempotency-Key`.
    - `DeleteBackup` is not a command: it needs a console session's password.
    - The offline commands (`app.OfflineRepository`) open the repository with the
      recovery key (`openWithRecovery`, shared with connect) and only read. They read a
      directory (`backupfs.Open`); an s3 repository must first be copied into one,
      because the s3 adapter opens its secret through the deployment's KMS.
    - `verify --offline` checks each backup's chain by following the hashes the
      manifests name back from it. Duplicate sequences, left by a run that wrote its
      manifest and then failed, therefore do not break the check. It applies the
      verification's quick or full checks and reports a class per backup; a manifest
      that does not open is `corrupt`.

## As built (2026-12-26, PLAN BQ.30)

What the build added to, or changed from, the proposal - each in its item above:

- **Import for disaster recovery** (item 5, PLAN BQ.28b): connecting gave a fresh
  deployment the keys but no record of the backups, so `POST
  /backup/destinations/{name}/import` registers them (`backup.imported`, trigger
  `import`). Imported backups are outside this deployment's chain, no plan's - no
  retention prunes them and they make no plan fresh - and are deleted only by hand. One
  import is bounded and resumable; its chain check is one pass and covers the link to a
  predecessor registered before.
- **One writer per repository** (item 9, reviews of BQ.21): the deployment slot's
  fingerprint on each destination, a restore-only deployment once another connects, and
  the connect's sweep fence (`@connect`, the sweep lease plus its margin).
- **Tombstones of forgotten backups** (item 9): a sweep removes a manifest only when a
  tombstone names it; `backup.tombstones_cleared` ends them.
- **`ca_pem` on s3 destinations** (item 8, PLAN BQ.28b): the destination's only roots.
- **A plan's buckets are sorted** (`Plan.Normalized`, in apply as well): the manifest
  requires them in order.
- **Restore rights key by key** (item 12, review of BQ.16-BQ.19): the initiator's own s3
  rights on each source and target key, as a copy would; question 166b.
- **Configuration restore** (item 12): only creates; API keys and targets that need a
  secret are not made; rules come back disabled, notification rules held back.
- **Golden file:** re-pinned five times before any release wrote schema 19 (below); the
  final sum is `99089865...6a520c`, frozen: a further change needs a schema 20. The
  review fixes of BQ.28b (imported runs refused by a plan's prune in apply, the bounds
  of an import) changed nothing the file holds.

Residuals, each also in the threat model:

- In disaster recovery, without the deployment's Raft record, a destination that drops
  its newest manifests is not detected.
- A filesystem destination, or an s3 destination without Object Lock, is not
  ransomware-proof.
- Sizes and the equality of chunks are visible to the destination, and deduplication
  can confirm a guessed file (question 158).
- Junk under manifest names - plantable by anyone who can write to the destination,
  without the key - is reported corrupt by every import that reads it, as nothing
  records it, so enough of it stalls imports until an operator removes it; a cursor or a
  record of corrupt names may come after the release.
- An s3 destination's listing pages through every name under the repository's prefix,
  foreign ones included, without a bound of its own.
- Two deployments' clocks must agree within the sweep margin (1 minute) for the
  connect's quiet period to hold; backup directory names are compared as bytes, so a
  case-insensitive filesystem's two spellings of one directory are not seen as one.
- Losing both the KMS key and the recovery key loses the backups.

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

## Re-pin of the golden file (2026-12-25)

`testdata/schema19.golden.txt` was frozen when schema 19 was announced (SHA-256
`d1503883...327fe`). The review of BQ.16-BQ.19 added, to schema 19, the fence of a sweep,
the fence of a put under a restore's claim, the API key of a restore's initiator, the
`denied` count and a plan's `last_slot` (items 6, 12, 15). No release has written schema
19 (the newest release, 0.22.0, is of schema 18), so the coordinator allowed one re-pin
instead of a schema 20: the generator (`-tags fixturegen`) wrote the file again with the
new commands among its steps (`backupdest.sweep`, `backupdest.unsweep`, a claim of the
current-state restore, an `object.put` under its claim, its end), the sum is now
`5a8bdf88...3c27e2`, and `TestRollingUpgradeFromSchema18ToSchema19` was run again. From
here the file is frozen again: a further change needs a schema 20.

**Second re-pin (2026-12-25, review of BQ.21).** Still before any release wrote schema 19,
the coordinator decided a second re-pin, for the **tombstones of forgotten backups**
(item 9): a `backup.pruned` now also writes, in the same transaction, one record per
destination of each run it forgets into the new bucket `backuptombstones`
(`"<destination>/<run>"` -> `{v, destination, repo_id, run, since}`, derived from the run
record, so the entry itself is unchanged), and the new command
`backup.tombstones_cleared` (`name` the destination, `ids` 1 to 64 runs) removes them;
removing a destination drops its tombstones. The generator wrote the file again with a
`backup.tombstones_cleared` among its steps and the bucket among those dumped; the sum is
now `edb637a6...e1a00a` (it was `5a8bdf88...3c27e2`), and
`TestRollingUpgradeFromSchema18ToSchema19` was run again. The file is frozen again.

**Third re-pin (2026-12-25, second review of BQ.21).** Still before any release wrote
schema 19, for **one writer per repository** (item 9): a destination record gains
`slot`, the fingerprint (SHA-256 over the length-prefixed fields) of the deployment slot
this deployment wrote into the repository's header when it created or connected it. A
put keeps the stored slot unless it names another (as it keeps the repository); a
connect writes the new one. The field is `omitempty`, so a record without it decodes as
a destination this deployment does not hold until it connects again. The generator wrote
the file again, its destinations carrying a slot; the sum is now `33c8605a...eb69c1` (it
was `edb637a6...e1a00a`), and `TestRollingUpgradeFromSchema18ToSchema19` was run again.
In its final check, without changing the file (its destinations are each put once): a
put that writes another slot than the stored one also takes the destination's sweep
fence for `SweepLease` (`backup.TakeOver`, holder `connect`, epoch + 1), the quiet
period of item 9; `Schema19ClockedContract` holds stores to it.

**Fourth re-pin (2026-12-25, PLAN BQ.21a).** Still before any release wrote schema 19, the
last minors of the review: the fence a connect takes is held by `@connect` - a name
`cluster.ValidateNodeID` refuses, so no node's ID can renew or end it - and lasts
`SweepLease` + `SweepMargin` (the budget for the clocks of the two deployments, item 9);
the file gains a step `backupdest.put of a connect (another slot)` on the configuration
destination, so the entry and the fence it leaves are pinned. The sum is now
`e353cd5e...91e4b8` (it was `33c8605a...eb69c1`), and
`TestRollingUpgradeFromSchema18ToSchema19` was run again. `MemBackupStore` is held to the
same clocked contract (`BackupStoreClockedContract`). The file is frozen: a further
change needs a schema 20.
In the same review, and without changing the file: a `backup.start` (startRun) that
forgets unsuccessful runs older than `keep_unsuccessful` now writes their tombstones as
`backup.pruned` does - a run may have written its manifest and ended before it completed
- and refuses a run ID that is tombstoned at either destination (`ErrTombstoned`, a
conflict). The file is frozen again.

**Fifth re-pin (2026-12-26, PLAN BQ.28b).** Still before any release wrote schema 19,
for the import of item 5 and the certificates of item 8: the command `backup.imported`
(a `run` record of trigger `import`), an s3 destination's `ca_pem` (the certificates its
endpoint is verified against, framed as `delivery.CheckCAFraming` checks in apply and
parsed by `delivery.CheckCA` in the use case, as a target's; `omitempty`, so a record
without it is a destination of the system's roots), and - found by the review of the
bucket-order fix - a `backupplan.put` whose buckets are out of order, which the apply
sorts (`Plan.Normalized` runs in `applyPutBackupPlan`). The generator wrote the file again
with steps `backupplan.put with its buckets out of order`, `backupdest.put of an s3
destination with its certificates`, `backup.imported of a data part` and `backup.imported
of its configuration part`; the sum is now `99089865...6a520c` (it was
`e353cd5e...91e4b8`), and `TestRollingUpgradeFromSchema18ToSchema19` was run again. The
file is frozen: a further change needs a schema 20.

## Tests (as built)

- Domain: table tests of destinations, plans, schedules, runs,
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
  nothing of it; one writer per repository (`TestOneDeploymentWritesARepository`,
  `TestAConnectStopsTheOtherDeploymentsSweep`); import (`TestBackupImport`,
  `TestBackupImportIsBounded`, `TestBackupImportContinuesAChain`,
  `TestBackupImportChecksTheLinkBetweenBatches`, `TestCheckChains`); the configuration
  restore (`TestConfigRestore*`); offline inspect and verify (`TestOffline*`).
- Rolling: `TestRollingUpgradeFromSchema18ToSchema19` from 0.22.0 (`c4eaaf45`).
- Integration and chaos (BQ.28, BQ.29): a second CactusFS with versioning and Object Lock
  as destination; PITR into a new bucket; DR into a fresh node with the recovery key;
  IAM and transformations restored into a fresh deployment; the leader killed in phases
  1 and 2; a destination down; a corrupt chunk; a node killed mid-restore.

## Open questions for Albie (threat model 149b, 149c, 150 to 166b)

Each stands at the default built - the first answer in each - until Albie decides.

149. *(Decided by Albie, 2026-12-24.)* Configuration is backed up, to a separate
     destination (item 2).
149b. Secrets in configuration backups: password hashes in, every other secret out (API
     keys and targets that need a secret are not restored)?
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
161. Lifecycle, transformation and replication rules restored disabled, notification rules
     held back?
162. Throughput defaults (concurrency 4, no rate limit)?
163. Release order: schema 19 after BN and BO?
164. `auditor` sees plans, runs and destinations, not contents?
165. Schedules in UTC unless a zone is set?
166. A plaintext `cactusfs backup extract` left out of Goal BQ?
166b. *(Review of BQ.16-BQ.19; numbered 167 before BQ.30, which the threat model gives to
     ADR-0059.)* A data restore asks `s3:GetObject` and `s3:ListBucket` on
     each source bucket by its name in the backup, as a copy would - the stricter reading.
     Is that right when the source no longer exists here (disaster recovery), or should
     `admin:StartRestore` alone stand for the right to read the backup?
