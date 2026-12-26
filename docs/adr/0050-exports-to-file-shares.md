# ADR-0050: Exports to file shares by an S3 client

- **Status:** accepted (2026-12-20, PLAN AS.13; proposed 2026-12-18, PLAN AS.0). Albie
  chose this design on 2026-12-18 (open question 95 answered: "the separate exporter",
  `cactusfs export`, an S3 client that mirrors a staging bucket into a mounted folder).
  Implemented by PLAN AS.10 to AS.12: `ports.ExportSource`/`ExportSink`, `app.Exporter`,
  `internal/adapters/exportdir`, `s3client.Reader`, `telemetry.NewExport`,
  `cmd/cactusfs/export.go`, the chart's `exporter.*`, the compose profile `export` and
  `deploy.sh`'s `EXPORT_*`. What was decided while it was built is written in below.
  Open questions 102 and 103 keep the defaults below until he answers them.
- **Deciders:** Albie (the goal and the choice), Claude (the design).
- **Builds on:** ADR-0006 (API keys, the single authorizer), ADR-0013 (lifecycle),
  ADR-0015 (the Helm chart), ADR-0033 (the deployment script), ADR-0049 (numbered
  copies).

## Context

Need 4 of PLAN Goal AS (ADR-0049, Context): copies named by their item and number, "to a
shared drive either an nfs or smb shared drive and filder". `CLAUDE.md` forbids the
server to do it itself:

- §3 and §10: never store or send object data unencrypted. NFSv3 sends in clear, and
  whether a share is encrypted (SMB3, NFS with krb5p) is the mount's business, not
  CactusFS's.
- §2 and §10: an object key never becomes a filesystem path.

A client that downloads objects is outside both rules: the plaintext leaves the store as
it does for any authorized GET, over TLS, and the paths are the client's.

## Decision

1. **A staging bucket fed by rules.** Transformations (ADR-0049) copy into a bucket - or
   a sub-bucket - kept for the export, named by `target_template`, so its keys are already
   portable.
2. **`cactusfs export`, a subcommand** of the one binary, not a role: an S3 client over
   TLS (1.2+, https only) with a dedicated, read-only, scoped API key. Its secret is read
   from a file, never from a flag or the environment, and never logged. Settings
   `CACTUSFS_EXPORT_{ENDPOINT,BUCKET,PREFIX,TO,ACCESS_KEY_ID,SECRET_FILE,CA_FILE,REGION,INTERVAL,LISTEN,LOG_LEVEL,OTLP_ENDPOINT}`
   with matching flags (`--to` for `CACTUSFS_EXPORT_TO`); JSON logs, `/healthz`,
   `/readyz`, `/metrics` (`cactusfs_export_files_total{outcome}`) in plain HTTP on a
   loopback address only, so that a container's probe is `cactusfs export probe`;
   traces. Decided while it was built (AS.11): `s3client.NewReader` takes a CA pool, not
   a `*tls.Config`, and builds its own TLS 1.2+ configuration, so no caller can turn
   verification off; it uses `net/http` directly with no proxy and no redirect, not the
   egress client, which refuses private addresses (ADR-0023) while the exporter's
   endpoint is usually the operator's own deployment on one.
3. **Keys become paths only through `bucket.ValidatePortablePath`** (built in AS.2: each
   segment 1 to 255 bytes of `[A-Za-z0-9._-]`, no leading dot, no trailing dot, not `.`
   or `..`, no Windows reserved base name, at most 1024 bytes and a set depth) **and
   `os.Root`**, which refuses `..`, absolute paths and symlinks that leave the directory.
   A key that fails is counted `refused` and skipped. Every segment is judged, so a
   numbered copy under a folder item Windows reserves (`aux/aux_0001.jpg`, ADR-0049
   item 2) is refused too. Decided while it was built (AS.10): keys that differ in case
   alone are refused after the first in key order, so a share that ignores case never
   sees two keys as one file; at most `app.MaxExportDepth` (32) segments.
4. **Atomic, additive writes.** A file is written as `.cactusfs-<rand>.part` with
   `O_EXCL`, synced, renamed into place, and its directory synced; stale `.part` files
   older than an hour are removed. A file present with the same size is skipped; one of
   another size is replaced by the same atomic rename (AS.10: nothing is removed without
   a replacement). Size and a single-part MD5 entity tag are verified; an object of parts
   is held to its size. The exporter never deletes anything at the
   destination (open question 102).
5. **Lifecycle bounds the staging bucket**: what was exported can expire there by a
   lifecycle rule (ADR-0013); the exporter does not delete in the store either.
6. **Deployment.** The chart: `exporter.enabled` (false), an existing PVC by
   `exporter.claimName` (so no dependency on a CSI driver), `exporter.secretName`, a
   Deployment under the restricted Pod Security Standard and a NetworkPolicy whose only
   egress is the release's S3 port and DNS. Compose: a service `exporter` under the
   profile `export`, a volume by `driver_opts` (nfs or cifs; empty, a plain volume). The
   declaration is kept as 0.22.0 made it: Docker Compose offers to recreate - empty - a
   volume whose options change, and with `-y` does so (2026-12-26, tested with Compose
   5.7.1). Whether a rootless engine makes it with the empty options is an open item of
   PLAN BQ.27. `deploy.sh`: `EXPORT_*`
   variables, on Kubernetes targets (on a Docker target the profile is run by hand).

## Consequences

- The data is in the store twice until lifecycle removes the staged copy.
- Plaintext rests on the share, under the operator's control; NFSv3 sends it in clear.
  The README tells operators to use SMB3 encryption or NFS with krb5p.
- Rootless Podman cannot mount NFS or CIFS volumes; compose exports need a rootful engine
  (open question 103).
- S3 reads are not audited today; the exporter's key is dedicated, so its use can be
  attributed (open question 102).
- Rename and fsync differ on NFS and SMB per platform; CI tests a directory only, and
  Windows UNC roots in `os.OpenRoot` need a Windows runner.

## Alternatives considered

- **A server-side export** that mounts the share: needs `CLAUDE.md` §3 and §10 amended
  and an ADR exception. Albie chose the client.
- **Encrypted files on the share:** useless to the people who read it.
- **Bucket notifications driving the exporter:** later; a periodic pass is enough to
  start with and needs no new delivery target.
