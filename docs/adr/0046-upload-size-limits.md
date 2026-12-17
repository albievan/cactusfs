# ADR-0046: Upload size limits - a user's own, or the deployment's default

- **Status:** proposed (2026-12-17, PLAN AM.0), before any code of entry schema 13.
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0005 (rolling upgrades of the entry schema), ADR-0006 (the single
  authorizer, the audit trail), ADR-0024 (quotas, the pre-check before a body is read),
  ADR-0026 (replication between sites), ADR-0037 (a user's version for If-Match, computed
  where the entry is applied), ADR-0039 (a deployment setting at a new entry schema, held
  to 503 below its level), ADR-0044 (name transformations and their skips).

## Context

Albie (2026-12-17): "when i add a new user i want to be able to specify the max size the
user can upload if i dont specify then it will need to fallback to the default max size i
also want to be able to set the default max upload file size in the settings menu."

Today every caller is bounded only by S3's maxima: 5 GiB for a single PUT or a part
(`object.MaxSize`) and 5 TiB for an object made by a multipart upload
(`object.MaxMultipartSize`). Quotas (ADR-0024) bound what a bucket holds in total, not
what one upload may be. A user is a record of the IAM state replicated through Raft; a
field added to it is read by every member that applies the entry, so a member of the
release before would drop it.

## Decision

1. **What is limited: the size of one object.** A single PUT's body, a multipart
   upload's total. Not a request rate, not a user's total storage (that is a quota's).
   S3's maxima stay on top: a single PUT or part is never over 5 GiB, an object never over
   5 TiB, whatever the limit.
2. **The effective limit** is the user's own (`iam.User.MaxUploadBytes`) when it is set,
   whether above or below the default, and the deployment's default otherwise
   (`object.EffectiveUploadLimit`). Both are 1 byte to 5 TiB; 0 on a user means "the
   default". The default is `object.UploadSettings.DefaultMaxBytes`, replicated with the
   metadata and set under Settings › Uploads (`/settings/uploads`); a deployment that has
   set none has the built-in 5 TiB (`object.DefaultUploadSettings()`), so nothing changes
   for any user or client until Albie sets it.
3. **Decided in the app layer only**, in `ObjectService`: `put`, `uploadPart`, `sealParts`
   and the cap of `write`'s counting reader - never in a handler, the state machine or
   the console. One choke point covers S3, the admin API's upload, copies and
   transformations.
   - A declared size over the limit (Content-Length, the decoded length of an aws-chunked
     body, a copy's source size) is refused after authorization and before any byte is
     read or the quota is asked.
   - A body of no declared size is cut by the counting reader of `write` at the limit;
     nothing over the limit is committed or acknowledged, and the data written is left
     for the collector, as any write that does not commit.
   - A part over `min(5 GiB, limit)` is refused. While a limit below 5 TiB applies, the
     running total of the upload (`UploadStore.PartsSize`, the sum of the stored parts,
     less a part being replaced, plus this one) over the limit is refused too, and the
     part's stream is capped at what is left. Concurrent parts may pass that check
     together; completion is authoritative: `CompleteMultipartUpload` sums the sealed
     parts exactly and refuses a total over the limit in force then, committing nothing
     and keeping the upload for the client to abort.
4. **Every path that stores bytes counts:** PutObject, UploadPart,
   CompleteMultipartUpload, CopyObject, UploadPartCopy, the console's upload, a
   transformation's copy (judged by the rule owner's limit; skipped with reason
   `too_large`) and a replica write (judged by the replication user's limit).
5. **Who is held to what.** An API key acts as its owner, so it is held to the owner's
   limit. Root, services and nodes have no user record and are held to the default
   (stricter reading; open question 85). A user who is gone, or one of another time of
   creation than the principal's, is refused access, as an authorization would be.
6. **When the limit is read.** The limit in force when a request begins applies to it, as
   an authorization does; a multipart upload is judged again at completion by the limit
   of then.
7. **Errors.** S3: 400 `EntityTooLarge` (with `ProposedSize` and `MaxSizeAllowed` when
   known). Admin API: 413 `EntityTooLarge`, the limit in bytes in `detail`. Both carry
   `object.TooLargeError{Size, Limit}`, which unwraps to `domain.ErrEntityTooLarge`. A
   refusal for size is counted (`cactusfs_upload_limit_refusals_total{api}`) and not
   audited: it is neither an authentication failure nor an authorization denial (§3).
8. **Who may change a limit.** A user's limit is set with the rest of the user, under
   `admin:PutUser`. The default is read with `admin:GetUploadSettings` and changed with
   `admin:PutUploadSettings`, both on the resource `upload-settings`
   (`arn:cactusfs:admin:::upload-settings`). The built-in roles are unchanged: the
   cluster-admin holds both, the auditor reads through `admin:Get*`. A change of either is
   an audited admin mutation (detail `default_max_upload_bytes`, `max_upload_bytes`); no
   new event type - it is exported as `cactusfs.audit.recorded.v1`.
9. **Entry schema 13.** The command `upload.settings.put` and a user record that carries
   `max_upload_bytes` are of schema 13. A member of 12 would drop the field silently and
   its replica would part from the others, so below metadata level 13 setting the
   default, or giving any user a limit, is refused with 503 (`ErrUnavailable`) and nothing
   is created or changed - a create that names a limit creates nothing. A user without a
   limit is written as before, at the schema it was. The read for enforcement
   (`UploadLimitOf`) never fails for the level: below 13 none can have been set, and the
   built-in default holds. The state machine refuses an IAM entry below 13 that carries a
   limit, as ADR-0039 does for its own.
10. **A user's version is unchanged without a limit.** `iam.User.Version()` appends the
    limit only when it is not 0, so the If-Match of every user without a limit is what
    0.10.0 computes, byte for byte. It is computed where the entry is applied
    (`raftmeta/iam.go`), by members of both releases, and must agree.
11. **Units.** The API speaks bytes (int64) everywhere: `User.max_upload_bytes`,
    `UserCreate.max_upload_bytes` (absent = the default), `UserUpdate.max_upload_bytes`
    (absent keeps, 0 removes), `Session.max_upload_bytes` (the caller's effective limit),
    `UploadSettings.default_max_upload_bytes`. The console shows and takes binary units
    (MiB, GiB, TiB), in which S3's maxima and the built-in default are exact.

## Consequences

- No upload over its user's limit is ever committed or acknowledged, on any path; the
  default path - no limit set - behaves as before, at one more metadata read a request.
- A limit below 5 TiB adds one read per part (`PartsSize`).
- A cluster that has set the default, or a user's limit, cannot go back to schema 12.
- Until every member is at level 13 neither can be set; uploads behave as in 0.10.0.
- Root and the services are bounded by the default: a default set low bounds root too
  (open question 85). Replicas and transformations are bounded by their user's limit,
  so a replica may be refused at one site that the other took (open question 86).
- Residual: concurrent parts may each pass the running total; only completion stops the
  object. The parts stay until the upload is aborted or expires.

## Alternatives considered

- **Enforced in the S3 handler or the console**: §2 and §10 forbid logic there, and
  copies and transformations would escape it.
- **Enforced in the state machine**: the bytes are written before the commit; the
  refusal would come after the cost, and the state machine does not see a part's stream.
- **A limit on a user's total storage**: what quotas are for (ADR-0024), and not what
  Albie asked.
- **The limit in `User.Version()` always**: changes the version of every user and breaks
  If-Match across a rolling upgrade.
- **No limit for root**: a default meant to bound every upload would not; the stricter
  reading is taken and left open for Albie.
