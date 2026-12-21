# Architecture decision records

An ADR records a decision that is expensive to reverse. Day-to-day decisions go in the
`## Decisions` table of `PLAN.md` instead.

An ADR is **required**, together with a migration and an upgrade test, before changing:

- the on-disk shard or metadata format,
- the Raft entry schema,
- the cryptographic design,
- where the object index lives (for example, a move to sharded Raft groups).

## Format

File name: `NNNN-short-title.md`, numbered in order from `0001`.

```
# NNNN. Title

Date: YYYY-MM-DD
Status: proposed | accepted | superseded by NNNN

## Context
What forces the decision.

## Decision
What we will do.

## Consequences
What becomes easier, what becomes harder, how upgrades and rollbacks work.
```

An accepted ADR is never edited to change its meaning; it is superseded by a new one.

## Index

| ADR | Title | Status |
|---|---|---|
| [0001](0001-on-disk-format.md) | On-disk format of drives and shards | accepted; implemented |
| [0002](0002-encryption.md) | Encryption at rest: streaming AEAD and envelope keys | accepted; implemented |
| [0003](0003-metadata.md) | Metadata: embedded Raft with a bbolt state machine | accepted; implemented; the single voter is superseded by 0005 |
| [0004](0004-erasure-and-topology.md) | Erasure coding, drive topology and self-healing | accepted; implemented; the one-node topology is superseded by 0005 |
| [0005](0005-cluster.md) | Cluster: replicated metadata, node RPC and distributed erasure sets | accepted; implemented |
| [0006](0006-iam.md) | Identity and access: policies, API keys, audit trail, Vault | accepted; implemented; what it says of the length of sessions and of a changed password is superseded by 0027; the rule of `Decide` is refined by 0028 (ownership of a version as a source of an Allow, for previews only) |
| [0007](0007-admin-api.md) | Management API, its documentation and the console | accepted; implemented |
| [0008](0008-object-versions.md) | Entry schema 2, the leader's time, and object versions in the metadata state | accepted; implemented |
| [0009](0009-object-lock.md) | Object Lock - where it is enforced, and the clock that decides | accepted; implemented |
| [0010](0010-key-hierarchy.md) | Key hierarchy - one data key, several uses | accepted; implemented |
| [0011](0011-bucket-policy-cors-tags.md) | Bucket policies, anonymous access, cross-origin rules and tags | accepted; implemented |
| [0012](0012-multipart-uploads.md) | Multipart uploads | accepted; implemented |
| [0013](0013-lifecycle.md) | Lifecycle rules, and a principal for what the node does by itself | accepted; implemented; amended 2026-12-14 (PLAN Goal AJ): managed through the admin API and the console, no change of rules - implemented (PLAN AJ.1, AJ.2, AJ.11: `/buckets/{bucket}/lifecycle`, the builder in a bucket's details) |
| [0014](0014-default-console-user.md) | A default console user | accepted; implemented |
| [0015](0015-helm-chart.md) | The Helm chart - a StatefulSet for every node | accepted; implemented |
| [0016](0016-object-access-and-schema-3.md) | Who uploaded and who read an object - and entry schema 3 | accepted; implemented; the rolling-upgrade test from schema 2 is not written |
| [0017](0017-sub-buckets.md) | Sub-buckets | accepted; implemented (PLAN C.0 to C.8b); amended by ADR-0038 (they follow their bucket) and ADR-0043 (no limit from entry schema 11; the authorizer reads one sub-bucket; paged lists, `listSubBuckets` deprecated) and ADR-0039 (nested from entry schema 12, to a depth set for the deployment) |
| [0018](0018-tag-rules-and-catalogue.md) | Tag rules, lower-case tags, and a catalogue of tags | accepted; **not implemented** beyond the domain rules, the port and the replicated store |
| [0019](0019-bucket-activity-and-schema-4.md) | Who created a bucket, its latest uploads and downloads - and entry schema 4 | accepted; implemented |
| [0020](0020-certificate-rotation.md) | Certificate rotation without restart | accepted; implemented |
| [0021](0021-sbom-and-signatures.md) | SBOMs and image signatures, made and verified offline | accepted; the gate is implemented; releases are signed keyless by the release workflow, which is written and has not run: no release is published yet |
| [0022](0022-settings.md) | Settings - declared once, shown for every node | accepted; implemented |
| [0023](0023-schema-5-usage-outbox-targets.md) | Entry schema 5 - bucket usage, the delivery outbox, targets, outbound connections | accepted; its rules of outbound connections are amended by 0029 for the update client (redirects, larger bodies); entry schema 5 is implemented in the state machine and the store and is announced (`MetadataVersion` 5), its bytes frozen; implemented since: outbound connections, targets as a use case, and the usage of buckets counted unasked, recounted and told (PLAN 8.0.12, 8.0.13, 8.3.1 to 8.3.6), the delivery worker and its status (PLAN 8.0.14), delivery to webhooks and NATS (ADR-0025, PLAN 8B), and replication between sites (ADR-0026, PLAN 8C) |
| [0024](0024-quotas.md) | Quotas | accepted; implemented (PLAN 8.3.1 to 8.3.6): the usage counter and recount, the quota use case and the pre-check, the management API, metrics and alerts, the console; its four open points keep their defaults |
| [0025](0025-bucket-notifications.md) | Bucket notifications and the export of the audit trail | accepted; implemented (PLAN 8.2.1 to 8.2.9): the notifier and the record, S3's configuration and the management API, the webhook and NATS publishers, the export of the audit trail, the console, `networkPolicy.egressTo`; its open points keep their defaults |
| [0026](0026-replication-between-sites.md) | Replication between sites, and the conflict rule | accepted; implemented (PLAN 8.1.1 to 8.1.10): replica mode and the replica requests and questions of the destination, the client of another site, the replication configuration in S3 and the management API, the replicator with later changes, the resync, the status with its metrics and alerts, two sites and chaos in the container tests, the console; its open points keep their defaults (18 to 22 added at its acceptance and its review, PLAN 8.1.11) |
| [0027](0027-session-lock.md) | A console session that locks while it uploads | accepted; implemented, the server and the console (PLAN L.0 to L.11) |
| [0028](0028-object-preview.md) | Previews of objects in the console | accepted; implemented (PLAN Goal O, O.0 to O.12; review in a browser and roll-out are O.14); amended 2026-10-16 to say what was built |
| [0029](0029-updates-and-upgrades.md) | Checking for the latest release, and upgrading from the console | accepted, pending Albie's review (the defaults of Goal P's questions taken 2026-11-09); implemented, off by default (PLAN P.1 to P.11; `make test-k8s` of the Kubernetes mode still to run); amends 0023 for the update client |
| [0030](0030-node-revocation-and-schema-6.md) | A node that leaves is revoked - and entry schema 6 | accepted; implemented (`MetadataVersion` 6, its bytes frozen); **not implemented:** an operator's command to remove another node, and taking a node off the record |
| [0031](0031-local-kms-wrapped-key-v2.md) | Wrapped keys of the local KMS, version 2 - a key of its own for every data key | accepted; implemented (audit L34); version 1 is still read; rolling a development cluster on the local KMS across it is open for Albie |
| [0032](0032-policy-builder.md) | The visual policy builder - a catalogue, validation and an explanation from the node | accepted (2026-11-18, PLAN 9.12); implemented (PLAN 9.1 to 9.10): the catalogue, located faults and the analysis, the explanation behind `ports.AccessExplainer`, the use cases, the contract and the console's builder and "Who may do this?"; what went beyond the text is in its "As built"; the four-node test (9.11) is done and the review in a browser (9.13) is to come; its open points are the threat model's questions 60 to 70, with their defaults |
| [0033](0033-deployment-script.md) | One deployment script for every container platform | accepted (2026-11-23, PLAN 10.12); implemented by PLAN 10.1 to 10.14 (`deploy/deploy.sh`); run on Docker Desktop and a remote k3s server in the acceptance of PLAN 10.13, and on Rancher Desktop 1.25 (moby, containerd, its Kubernetes) in PLAN 10.6; its open points (questions 72 to 80 of the threat model) keep their defaults until Albie answers |
| [0034](0034-bucket-list-filtered-by-access.md) | The list of buckets shows a caller the buckets they may list | accepted (2026-12-09, PLAN Goal R); implemented by PLAN R.1 to R.5 (`internal/app/visibility.go`, shared with the search) |
| [0035](0035-bucket-links.md) | What is linked to a bucket, and its full resource names | accepted (2026-12-09, PLAN Goal T); implemented by PLAN T.1 to T.6 (`internal/domain/iam/links.go`, `GET /buckets/{bucket}/links`) |
| [0036](0036-password-reset-by-email.md) | Email, and resetting a password by it | accepted (2026-12-09, PLAN Goal W); implemented by PLAN W.1 to W.8 (`internal/app/mail.go`, `internal/app/passwordreset.go`, `internal/adapters/mail/smtp`, metadata schema 7) |
| [0037](0037-user-policies-and-versions.md) | Policies of a user's own, and changes of users and groups at a version | accepted (2026-12-10, PLAN Goal AA); implemented by PLAN AA.1 to AA.5 (`User.Policies`, `User.Version`, `ReplaceUser`, `ReplaceGroup`, metadata schema 7) |
| [0038](0038-sub-buckets-follow-their-bucket.md) | A sub-bucket follows its bucket | accepted (2026-12-12, PLAN Goal AB); amends ADR-0017; implemented by PLAN AB.2 (`iam.Request.Follows`, `SubBucketService`); amended by ADR-0043 (creation uncounted from schema 11, one sub-bucket read, paged lists) and ADR-0039 (a nested sub-bucket follows its parent) |
| [0039](0039-nested-sub-buckets.md) | Nested sub-buckets, their depth a setting (entry schema 12) | accepted (2026-12-15, PLAN AK.9; proposed in AK.0; Goal AC); amends ADR-0017, ADR-0038 and ADR-0043; implemented by PLAN AC.1 to AC.7 with AK.3 (`bucket.ValidateSubBucketPath`, `SubBucketSettings`, entry schema 12, the authorizer's chain with `sameChain`, `/settings/sub-buckets`, `parent` on `/buckets/{bucket}/subbucket-pages`, Settings > Sub-buckets); residual: a policy changed and changed back between two reads of one request (ABA); amended by ADR-0047 (depth 0 at entry schema 14, a path of at most 959 bytes, the chain in one read) |
| [0040](0040-activities.md) | Activities: bulk deletions run on the server, under a governor | accepted (2026-12-13, PLAN Goal AG); implemented by PLAN AG.1-AG.7 (`app.ActivityService`, `app.Governor`) |
| [0041](0041-durable-deletions-and-schema-10.md) | Bulk deletions that survive their node (entry schema 10) | accepted (2026-12-14, PLAN AG.11); amends ADR-0040; implemented by PLAN AG.11 (`activity.Record`, `ports.ActivityStore`, raftmeta schema 10); amended 2026-12-15 (PLAN Goal AJ): only deletions are resumed, and the `PasswordChangeMargin` rule of a mark applies to activities |
| [0042](0042-host-locations.md) | Where a node's data is on its server | accepted (2026-12-14, PLAN Goal AI); amends ADR-0033 (§4, §6) |
| [0043](0043-sub-buckets-without-a-limit.md) | Sub-buckets without a limit (entry schema 11) | accepted (2026-12-14, Albie's answer; PLAN AJ.0); amends ADR-0017 and ADR-0038; Goal AC moves to schema 12; implemented by PLAN AJ.4 to AJ.12 (entry schema 11, `GetSubBucketAccess`, `ListSubBucketsPage`, `/buckets/{bucket}/subbucket-pages`, the console's pages, four nodes and the rolling upgrade from schema 10); amended by ADR-0039 (the chain read a level at a time, `parent` on the paged list) |
| [0044](0044-name-transformations.md) | Name transformations - copies into sub-buckets by a file's name | accepted (2026-12-15, PLAN AJ.13); implemented by PLAN AJ.3 to AJ.12 (`bucket.Transformations`, `app.TransformService`, `app.TransformExecutor`, the outbox consumer `t:<bucket>`, Run now, `/buckets/{bucket}/transformations`, the console's builder); residual: a failed stop of a console owner's rules is retried in memory only; amended by ADR-0045 (a target sub-bucket, document version 2 at entry schema 12); amended by ADR-0049 (accepted 2026-12-20: a name builder, a target template, numbered copies) |
| [0045](0045-transform-target-sub-bucket.md) | A transformation into a sub-bucket of its target | accepted (2026-12-15, PLAN AK.9; proposed in AK.0; Goal AK); amends ADR-0044; released with ADR-0039 at entry schema 12; implemented by PLAN AK.1 to AK.6 (`TransformRule.TargetSubBucket`, transformations document version 2, the skips `no_target_sub_bucket` and `sub_bucket_too_deep`, `web/src/ui/SubBucketTree.tsx`); residuals: an item's sub-bucket may be made before the copy is refused, and a removed target sub-bucket is never made again (open for Albie); amended by ADR-0047 item 10 (a target prefix and suffix, document version 3 at entry schema 14, Goal AQ); amended by ADR-0049 item 2 (accepted 2026-12-20: a target template below the target sub-bucket) |
| [0046](0046-upload-size-limits.md) | Upload size limits - a user's own, or the deployment's default (entry schema 13) | accepted (2026-12-18, PLAN AM.10; proposed in AM.0; Goal AM); implemented by PLAN AM.1 to AM.9 (`object.UploadSettings`, `iam.User.MaxUploadBytes`, `ports.UploadSettingsStore`, `app.UploadSettingsService`, the checks of `app.ObjectService`, `/settings/uploads`, Settings › Uploads, the transformation skip `too_large`); one-way at entry schema 13 for every cluster that reaches level 13; residuals: concurrent parts pass the running total until completion, and a refused body over 8 MiB may be seen as a reset behind a proxy (open questions 85 to 87 for Albie) |
| [0047](0047-sign-ins-and-unlimited-sub-bucket-depth.md) | The last sign-in, and sub-buckets without a depth limit (entry schema 14) | accepted (2026-12-18, PLAN AP.11; proposed in AP.0; Goals AP and AQ); amends ADR-0039 items 1, 4, 6 and 8, and (item 10, Goal AQ) ADR-0045; implemented by PLAN AP.1 to AP.8, AP.13 and AQ.1, AQ.2 (`usersignins` and `iam.User.LastSignInAt`, `GET /keys`, `max_depth` 0 with `unlimited`, the 959-byte path, `ports.BelowLevelError`, `GetSubBucketChainAccess`, `TransformRule.TargetPrefix`/`TargetSuffix` and transformations document version 3, the Users list and API keys tab); one-way at entry schema 14 for every cluster that reaches level 14; four choices are defaults until Albie confirms them (open questions 88 to 91), and the cost of a deep chain is open question 92; item 10 amended by ADR-0049 (accepted 2026-12-20: a target template covers the prefix and suffix) |
| [0048](0048-s3-reachable-on-the-lan.md) | S3 reachable from the LAN by default, on every deployment target | proposed (2026-12-18, PLAN Goal AR); amends ADR-0033 section 8; implemented by PLAN AR.1 to AR.5 (the chart's NodePort 30900 and open `clientsFrom`, `K8S_S3_ALLOW_FROM=any` and `none`, `BIND=0.0.0.0`, `CACTUSFS_TLS_HOSTS` for `dev-init` and compose, `CE_HOST`'s HostName in the development certificate); the admin port unchanged; open questions 93 and 94 |
| [0049](0049-name-and-target-builder.md) | A name and target builder, numbered copies and a source tree (entry schema 15) | accepted (2026-12-20, PLAN AS.13; proposed in AS.0; Goal AS); amends ADR-0044 items 2, 3, 8, 10 and 11, ADR-0045 item 2 and ADR-0047 item 10; implemented by PLAN AS.1 to AS.9 (`bucket.NameBuilder`, `bucket.TargetTemplate`, `bucket.ValidatePortablePath`, document version 4, `ports.TransformNumbers`, entry schema 15 `raftmeta/schema15.go`, `/buckets/{bucket}/transformation-rules`); the console's builder by AS.14; open questions 97 to 101 and 104 |
| [0050](0050-exports-to-file-shares.md) | Exports to file shares by an S3 client | accepted (2026-12-20, PLAN AS.13; proposed in AS.0; Goal AS); the client-side exporter `cactusfs export` chosen by Albie (open question 95); implemented by PLAN AS.10 to AS.12 (`app.Exporter`, `exportdir`, `s3client.Reader`, the chart's `exporter.*`, the compose profile `export`); open questions 102 and 103 |
| [0051](0051-sharing-by-email.md) | Sending a file by email with a one-time link and a one-time password (entry schema 16) | accepted (2026-12-20, PLAN AT.16; proposed in AT.0; Goal AT); Albie decided open questions 105 (the capability link), 106 (the AE-2 writer on stdlib primitives), 116 (two emails) and 119 (the trusted-proxies setting) on 2026-12-19; implemented by PLAN AT.1 to AT.15 (`internal/domain/share`, the messages in `internal/domain/mail`, `internal/adapters/aeszip`, entry schema 16 `raftmeta/schema16.go`, `app.EmailShareService`, `app.ReceiveService`, `app.ShareSweeper`, the `/email-shares` and `/settings/sharing` endpoints, `--trusted-proxies`, the console's Email button, recipient's page, Settings › Sharing and Email shares); one-way at entry schema 16; open questions 107 to 115, 117 and 118 |
| [0052](0052-sub-bucket-removal-and-original-filename.md) | Removing sub-buckets with what is in them, and the original file name of a copy | accepted (2026-12-20, PLAN Goal AW); Albie answered its open questions 120 (a ticked sub-bucket asks for the password) and 121 (`original_filename` is lineage) on 2026-12-21 (Goal AX); no schema change |
| [0053](0053-per-user-sharing-limits.md) | Who may send by email, who sees every share, and per-user sharing limits (entry schema 17) | accepted (2026-12-21, PLAN Goal AY); Albie's answers to open questions 107 to 113; entry schema 17 |

"Implemented" is the state of the code when the row was last changed - each row names
the PLAN step, or the date, it was written at (0001 to 0028 on 2026-10-16); `PLAN.md`
has the step behind each.
The ADRs of 0007 and later write their title as `ADR-NNNN: Title` and their status in a
list at the top; the format above is that of the first six.
