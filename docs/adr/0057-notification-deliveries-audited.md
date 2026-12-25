# ADR-0057: Notifications sent, and where, in the audit trail (entry schema 18)

- **Status:** accepted as built (2026-12-24, PLAN BO.1 to BO.12; see "As built" for
  where the build differs). Not yet released: the gates, the version and the deploy are
  PLAN BO.13. The choices below remain defaults until Albie answers open questions 143
  to 148 of the threat model.
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0006 (the audit trail: append-only, hash-chained), ADR-0023 (the
  outbox, its acknowledgement, targets), ADR-0025 (delivery, classes, the export of the
  audit trail through a target).
- **Amends:** ADR-0006 ("Auditing every successful object read and write is not done"
  gains "except as notifications sent"), ADR-0023 (`outbox.ack` carries a delivery
  report) and ADR-0025 (deliveries are audit records; Failed and Stalled are records).
- **Entry schema 18, shared with ADR-0056 (PLAN Goal BN): one rise, one release.** BO's
  delivery report on `outbox.ack` and BN's scoped `target.put` are both schema 18. Deploy
  only at Albie's word, with a copy of the metadata taken first.

## Context

Albie, 2026-12-24: "make sure to capture notifications being sent and to which endpoint
etc. in the audit log"

1. The delivery worker on the leader sends a target's outbox rows and acknowledges them
   through Raft (`outbox.ack`, `ackOutboxCmd`) at most once a second or every 100 items
   (`DeliveryAckInterval`, `DeliveryBatch`); acknowledged rows are trimmed. Nothing of
   a delivery is kept but the cursor and the target's status (a class, never words).
2. The audit trail records admin mutations, authentication failures and authorization
   denials, appended in the state machine (`appendAudit`) in the transaction of the
   change. A successful object write is not audited (ADR-0006).
3. A target with `audit: true` is sent the audit trail itself (ADR-0025), acknowledged by
   `audit_acked`. Recording that export would make records that are exported, which
   would make records: a loop.

## Decision

1. **One audit record per notification delivered or refused**, made in apply from the
   leader's acknowledgement: `outbox.ack` carries a **delivery report**
   (`delivery.AckReport`: the node, the mode, and per item its `seq`, attempts, class and
   status class). The state machine appends one record per reported item **in the same
   bbolt transaction that moves the cursor**. No extra Raft entry; exactly once per
   acknowledgement, because only items in `(acked, upto]` of this target's notification
   consumer are recorded - an acknowledgement sent again by a new leader moves nothing and
   records nothing; crash-safe, because the cursor and the records commit together. The
   record's time is the entry's leader time, so every member computes the same hash.
2. **The record.** Action `notification:Delivered` (sent, acknowledged) or
   `notification:Refused` (a per-message refusal the target passes, ADR-0025's
   `Class.Passes`); actor `system`; resource `arn:cactusfs:admin:::target/<name>`;
   details:
   - `event_id`, `event` (`s3:ObjectCreated:Put` and so on), `bucket`, `key`, `version`;
   - `target`, `kind` (`webhook` or `nats`);
   - `endpoint` - the origin only (`https://host:port` of a webhook, the server of a NATS
     target) - and `endpoint_path_set` (`true` when the endpoint has a path);
   - `attempts`, `class`, `status` (`2xx`, `4xx`, `5xx`, or `ack` for NATS), `node`.

   **Never** the endpoint's path or query (it may be a credential, as in a webhook URL
   with a token), a secret, the signing key, the body, the NATS subject (open question
   147), or object contents. `delivery.EndpointDetails(Target)` makes the two endpoint
   fields, and is the only place they are made (open question 143).
3. **Failures of a run.** `notification:Failed` (the start of a run of failures of a
   target: a class that holds it) and `notification:Stalled` (the target shown stalled)
   are written by the leader through `app.Auditor`, at most one a minute a target; the
   next carries the count of those suppressed. A target recovering writes nothing of its
   own: its next `Delivered` has `attempts > 1`.
4. **Mode.** `CACTUSFS_NOTIFICATION_AUDIT` (flag `--notification-audit`): `each`, the
   default, or `failures` - only `Refused`, `Failed` and `Stalled` (open question 144).
   The mode is written into the report, so apply does not read a node's setting and every
   member decides alike.
5. **No loop.** Exporting the audit trail to a target with `audit: true` is not recorded
   per record; its trace is `audit_acked`. Its `Failed` and `Stalled` are at most one per
   10 minutes a target. A target that both takes notifications and is sent the trail has
   its notifications recorded, each record exported once, and the export not recorded:
   one record per notification, never more (open question 148: no hourly summary).
6. **Scope.** Notification consumers of webhook and NATS targets. Not replication sends
   (open question 146), not transformations, not the audit export.
7. **The test of a target** (ADR-0056) is recorded `admin:TestTarget` on the same
   resource with the same endpoint details.
8. **Reading them.** `GET /audit` gains server-side filters: `action` (repeatable, at
   most 8, exact or ending in `*`, such as `notification:*`) and `resource`; the answer
   echoes `filter` and `scanned_to`, a scan bounded at 10 000 records, which verifies the
   chain of what it scanned. The console's Audit log offers Action (All, Notifications,
   Sign-ins, Changes, typed) and Resource in the address, and Settings > Notification
   links each target to its records. Additions to the contract only.
9. **Who reads them.** Whoever may read the audit trail (`admin:GetAuditLog`:
   `cluster-admin`, `auditor`) and every target with `audit: true` now learns the bucket
   and key of every notified write (open question 145: the alternative is the SHA-256 of
   the key).

## Rolling upgrades

- **Entry schema 18**, one rise with ADR-0056. An `outbox.ack` with a report is schema 18
  and is proposed only at metadata level 18. Below it the worker sends the
  acknowledgement without the report (`ports.AckResult.Recorded` false), logged once:
  nothing is recorded, and delivery is unchanged.
- A member of the release before cannot apply a schema-18 entry; the level rule keeps
  one from being proposed while such a member remains. Once a report is applied the
  state holds records of the new actions; it is of schema 18 and one-way, as ADR-0056
  says. `TestRollingUpgradeFromSchema17ToSchema18` covers both goals.
- The audit chain is unchanged in form: the new records are ordinary records.

## Consequences

- About +60 to 100 % of metadata bytes per notified write, kept for ever (audit records
  are never deleted); up to 16 records a write (`bucket.MaxDocumentTargets`). An
  operator who cannot afford it sets `failures`.
- The audit trail now holds object keys and buckets of notified writes; audit-export
  targets receive them.
- `Failed`/`Stalled` and the test go through `Auditor`, which costs a Raft entry each,
  bounded as above.
- `AckOutbox` gains a parameter and a result: every caller and the porttest fake change.

## Alternatives considered

- **One record per batch.** Refused: a record cannot hold 100 event IDs within the
  audit line's bounds, and the rows it would point to are trimmed.
- **Records published by the worker through `Auditor`.** Refused: one Raft entry per
  notification, and a crash between sending and recording loses or doubles a record.
- **The full endpoint, or a hash of it.** The path may be a credential; a hash of a
  low-entropy path can be guessed.
- **Recording the audit export.** A loop (item 5).
- **Mode `failures` by default.** Albie asked for each notification and its endpoint.

## Tests

- Domain: `AckReport.Validate` tables, `FuzzAckReport`; a property test that no record
  holds a sealed path, a secret or a key; `EndpointDetails` tables (paths, queries,
  user-info never kept).
- raftmeta: three members compute equal hashes; each acknowledged item recorded exactly
  once (property), an acknowledgement sent again records nothing; below level 18 no
  report.
- App: the worker's report kept per item and cleared only on a successful
  acknowledgement; `failures` mode; Failed and Stalled bounded with a fake clock; the
  loop test (an `audit: true` target failing every other attempt for a simulated hour:
  at most 6 records; none once recovered).
- Adapters: the webhook sets `Error.Status`; NATS success is `ack`; leak tests.
- Integration and chaos: one `Delivered` per event ID per target with every field and no
  path, token or key in the exported trail; the leader killed - still exactly one, equal
  hashes; a 401 gives `Failed` then `Stalled`, fixed gives `Delivered` with
  `attempts > 1`; an `audit: true` target - no loop for 30 s; the upgrade from 17.

## As built (2026-12-24)

- **The report.** `ports.Outbox.AckOutbox(..., report *delivery.AckReport)` returns
  `ports.AckResult{Unrelated, Recorded}`. The worker (`DeliveryWorkerConfig.NodeID`,
  `.NotificationAudit`) keeps per target what it reported and clears it only on an
  acknowledgement that succeeded; at level 17 the report is left out. Apply records the
  items in `(acked, upto]` of the target's notification consumer, a row already trimmed
  recorded with `row: dropped`.
- **`event` is the change as the outbox row names it** (`put`, `delete`,
  `delete-marker`, ...), not S3's event name of item 2: the row holds that word, and
  the record is made in apply from the row.
- **Failures.** `app.failureAudit`: `notification:Failed` at the start of a run,
  `notification:Stalled` once shown stalled (`app.DeliveryStallAfter` failures, or a
  class that stalls at once, such as `auth`), one a minute a target
  (`app.FailureAuditEvery`), one in 10 minutes for a target sent the trail and for the
  export (`app.AuditTargetFailureAuditEvery`); `suppressed` counts what was held back.
- **The setting** `notification-audit` / `CACTUSFS_NOTIFICATION_AUDIT` (`each` or
  `failures`), of scope "every node alike", in the help, README, ARCHITECTURE and
  `deploy/cactusfs.env.example`.
- **Filters.** The filter is `audit.Filter` in `internal/domain/audit` (the plan named
  `ports.AuditFilter`): it is a value with rules (`Validate`, `Matches`), so it is a
  domain type, as `delivery.AckReport` is. `IAMService.AuditSearch` scans at most
  `audit.MaxScan` (10 000) records a call in chunks of 1000, through `ReadAudit`, which
  verifies the chain of what it reads. The console's Audit log reads one action at a
  time from the address (the API takes up to 8); "Go on searching older records" is a
  link, never followed unasked; a node that does not echo `filter` is said to be of an
  older release and its records are not shown as filtered.
- **Tests.** The failures mode across a cluster is tested in the binary
  (`TestNotificationsAuditedWhenTheyFail`) and in the use case, not in a second
  four-node cluster; `TestNotificationsAreAuditedAcrossTheCluster` covers the rest of
  item "Tests" on four nodes.

## Open questions (threat model 143 to 148)

143. "Which endpoint": the origin and `endpoint_path_set` enough, never the path?
144. The default mode `each` rather than `failures` (cost +60 to 100 % metadata per
     notified write, kept for ever)?
145. Object keys in the trail, visible to `auditor` and to audit-export targets - or the
     SHA-256 of the key?
146. Record replication sends too?
147. The NATS subject in the record?
148. An hourly summary for audit-export targets? (default: no)
