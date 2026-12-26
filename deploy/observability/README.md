# Observability pack

Alerting rules and dashboards for a CactusFS deployment. Nothing here is needed to run
CactusFS, and nothing here fetches anything: the dashboards use panels of Grafana itself
and name no address. The metrics themselves are listed, with their types and labels, in
[`docs/ARCHITECTURE.md`](../../docs/ARCHITECTURE.md), and a test holds that list to the
binary.

| | |
|---|---|
| `rules/cactusfs.rules.yaml` | Prometheus recording and alerting rules. Every alert has a `severity` (`critical` or `warning`), a `summary` and a `description`; none carries a bucket, a key or a credential |
| `rules/cactusfs.rules.test.yaml` | Their unit tests, for `promtool test rules`: for each alert a series that fires it and one that does not, with the arithmetic in comments |
| `dashboards/cactusfs-overview.json` | Nodes, versions, the S3 API at a glance; the metadata group, readiness, drives and node certificates |
| `dashboards/cactusfs-api.json` | The S3 API and the management API by operation and status |
| `dashboards/cactusfs-storage.json` | Every outbound port; healing, scrubbing, garbage collection, lifecycle rules; the drives; the calls between nodes |

## Scraping

`/metrics` is on the admin port (9001), over TLS, and requires
`Authorization: Bearer <access key ID>:<secret>` of an API key whose owner is allowed
`admin:GetMetrics` - make a user with a policy that allows that action and nothing else,
and a key for it, rather than giving the scraper the root key. **The rules and
dashboards expect the job to be named `cactusfs`.**
Scrape every node, not a load balancer in front of them - and every node whatever its
roles: the gauges of the metadata group and of the drives come from the nodes that vote
and store, which need not be gateways. A node that is still starting refuses its scrape.

```yaml
scrape_configs:
  - job_name: cactusfs
    scheme: https
    metrics_path: /metrics
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/secrets/cactusfs-metrics   # <access key ID>:<secret>
    tls_config:
      ca_file: /etc/prometheus/secrets/cactusfs-ca.crt
    static_configs:
      - targets: [node1.example.test:9001, node2.example.test:9001]
rule_files:
  - cactusfs.rules.yaml
```

On Kubernetes with the Prometheus Operator the Helm chart renders a PodMonitor, which
selects every pod of the release, and a PrometheusRule instead (`podMonitor.enabled`,
`prometheusRule.enabled`, both off by default; see
[the chart's README](../helm/cactusfs/README.md)). The PodMonitor always checks the
certificate of the pod it scrapes - against `podMonitor.tlsConfig.serverName`, which
must be given, and the CA of `tlsConfig.caSecret` when one is named: the chart has no
value that turns the check off, because the credential would then go to whoever
answers. The chart carries a copy of the rules in
`deploy/helm/cactusfs/files/cactusfs.rules.yaml`: change both files together - the gate
fails when they differ.

## Dashboards

Import the JSON files, or provision them from a directory. Each has a variable for the
Prometheus data source (`DS_PROMETHEUS`) and one for the nodes shown.

## What the alerts cover

| Group | Alerts on |
|---|---|
| `cactusfs.availability` | a node that does not answer, no node at all, restarts, mixed versions |
| `cactusfs.api` | server errors and slowness of the S3 and the management API |
| `cactusfs.storage` | the KMS, shard operations, objects that cannot be rebuilt, shards rebuilt, lifecycle rules, reads not counted |
| `cactusfs.metadata` | no leader of the metadata group, elections that do not stop, a node behind, an upgrade of the schema that is not finished |
| `cactusfs.drives` | a drive that is offline, a drive that is nearly full |
| `cactusfs.quotas` | a bucket at its quota, quotas that no node can say anything of, a recount that found the usage of a bucket counted wrong |
| `cactusfs.delivery` | a row of the outbox that has waited more than 15 minutes for a webhook or a NATS server (`CactusFSDeliveryStalled`, by kind of target), an outbox at its bound that drops rows (`CactusFSOutboxDropping`) |
| `cactusfs.replication` | a version that has waited more than 15 minutes to be sent to another deployment (`CactusFSReplicationLag`), a resync held at a version for 15 minutes (`CactusFSReplicationResyncHeld`) |
| `cactusfs.backup` | a backup plan with a schedule that has had no backup succeed in the last 26 hours, or none since it was made more than 26 hours ago (`CactusFSBackupStale`; ADR-0058) - 26 hours fits a daily schedule: raise it in your copy for plans that run less often; no node able to read the freshness of backups for 30 minutes (`CactusFSBackupFreshnessUnknown`) |
| `cactusfs.nodes` | a node certificate that ends within 14 and within 3 days, a certificate on disk that was refused, refused handshakes, failing calls between nodes, a node that is not ready |
| `cactusfs.audit` | an audit trail that cannot be written |

A drive is named in an alert by its generated ID, never by its directory.

No alert names a bucket. The gauges of quotas (`cactusfs_buckets_quota`) are the same on
every node that is current and are taken with `max` across the job, never summed; they
are absent where a node cannot say - below metadata level 5, and when it cannot read the
buckets - so `CactusFSBucketQuotaFull` cannot fire while no node says, and
`CactusFSBucketQuotasUnknown` fires instead when that lasts half an hour at level 5 with
a node ready. `cactusfs_bucket_usage_drift_total` is counted once, by the node that ended
the recount, and its alert names that node, whose log names the bucket. Which bucket is
full is in the console's grid of buckets and in each bucket's usage
(`GET /api/v1/buckets/{bucket}/usage`).

No alert names a target either. The series of delivery are exposed by the node that leads
the metadata group only and are taken with `max` across the job. A target that holds its
rows shows in `CactusFSDeliveryStalled` once its oldest row has waited 15 minutes; when
the outbox reaches its bound its oldest rows are dropped and lost to the targets that had
not passed them - `cactusfs_outbox_dropped_total` rises (a count the metadata keeps, which
a new leader shows as it found it), `CactusFSOutboxDropping` fires, the target's status
says what it lost, and the audit trail has a record `system/outbox`, at most one a minute
plus one when a node's lead ends. `CactusFSDeliveryStalled` keeps firing until the oldest
row has been younger than 15 minutes for 15 minutes, so a target that keeps just up does
not make it come and go; `CactusFSOutboxDropping` compares the count with the least of
the last 15 minutes rather than taking `increase()`, so a count that falls (a state
restored from an older snapshot) is not read as rows dropped.
Which target is in each target's status (`GET /api/v1/targets/{name}/status`).

Replication to another deployment (a target of kind `s3`) is `CactusFSReplicationLag`'s,
not `CactusFSDeliveryStalled`'s: one cause, one alert. It reads
`cactusfs_replication_lag_seconds`, the age of the oldest row that waits for any other
deployment - the leader's, taken with `max` - and fires above 15 minutes, held as
`CactusFSDeliveryStalled` is; `cactusfs_replication_lag_entries` says how many rows wait.
While a leader of a release before PLAN 8.1.7 leads - a rolling upgrade - it reads
`cactusfs_delivery_oldest_pending_seconds{kind="s3"}` instead, the same number.
A stalled target (a key refused, a bucket there gone, without versions, no replica of
this deployment, without Object Lock for a locked version, or full) fires it, and so does
a link that carries less than is written, or one version that takes longer than 15
minutes to cross. No metric of replication names a bucket or a target: how one bucket
stands - pending and failed versions, the target's state and the class of its last
failure, its resync - is `GET /api/v1/buckets/{bucket}/replication/status`. The traffic
is `cactusfs_replication_bytes_total`, the versions sent or given up on
`cactusfs_replication_versions_total{result}`, and the resyncs the leader walks
`cactusfs_replication_resyncs{state}` (walking, held, waiting) and
`cactusfs_replication_resync_events_total{event}` (held, preempted, restarted). A resync
held at a version by a failure fires `CactusFSReplicationResyncHeld` once it has been held
for 15 minutes - the hold of `CactusFSDeliveryStalled` - whether or not the outbox has
anything for its target; the target's status, and the status of the bucket's
replication, show it as the target's state and class meanwhile. A resync that keeps
beginning again is a target that keeps losing rows, which `CactusFSOutboxDropping`
shows; the events have no alert of their own.

Backups (ADR-0058) are `CactusFSBackupStale`'s. It fires when a plan with a schedule has
had no backup succeed for more than 26 hours, held for 15 minutes. It reads
`cactusfs_backup_stalest_plan_last_success_timestamp_seconds`: of each plan with a
schedule, the cut of its newest backup that succeeded - or the plan's creation, when none
has - and the earliest of those. A plan that fails is not hidden by another that
succeeds, and a new plan has a day before it fires. No metric names a plan:
`GET /api/v1/backups`, or the console's Backups page, says which plan's runs failed and
the class of each failure.

While a node cannot read the freshness - its metadata does not answer in time - that
gauge is absent, and `cactusfs_backup_freshness_known` is 0; the node logs "the freshness
of backups could not be read" (the first time, then at most every ten minutes).
`CactusFSBackupFreshnessUnknown` fires when no node of a job has been able to say for 30
minutes, so that `CactusFSBackupStale` cannot go quiet unseen.

**Changing its threshold.** 26 hours (93600 s) is a daily schedule and two hours of slack.
For plans that run less often, raise it: a weekly plan wants a week and a day, `691200`:

```yaml
- alert: CactusFSBackupStale
  expr: time() - max by (job) (cactusfs_backup_stalest_plan_last_success_timestamp_seconds) > 691200
```

The threshold is one for every plan of the deployment: with daily and weekly plans
together, the weekly threshold lets a failing daily plan go unseen for a week.

Change it in your copy of `rules/cactusfs.rules.yaml` (and its test, if you run
`promtool test rules` on your copy). The chart's PrometheusRule carries this file as it
is written: to run another threshold there, leave `prometheusRule.enabled` false and
apply your copy as a PrometheusRule of your own.

## What is not here yet

There is no alert on a scrubber that has stopped (the count of passes cannot tell a long
pass from a stuck one; it needs a gauge of the last finished pass) and none on requests
refused while a node starts (there is no count of them). The comment at the end of the
rules file lists both. An alert is not written before its metric exists - a rule on a metric that does not
exist never fires.

The end of the certificate clients are shown (`cactusfs_tls_certificate_not_after_seconds{use="s3"}`)
is exposed and in no alert: the two alerts on a certificate that ends read the node's.
Write one with the margin your own renewal has.

## Certificates and handshakes

Certificates are replaced without a restart (ADR-0020), and three metrics say how that
went, for the node's certificate (`use="node"`) and for the one clients are shown
(`use="s3"`): when the certificate in use ends, whether the files hold something that
was refused (`cactusfs_tls_reload_pending`, what `CactusFSCertificateReloadRefused`
reads), and how often what for (`cactusfs_tls_reload_refused_total`). After a
replacement `cactusfs_node_certificate_not_after_seconds` is the new certificate's end.

`cactusfs_node_handshakes_refused_total` counts every handshake with another node that
this node refused, once: on the node RPC port, on the Raft port - a node that is not
admitted there, and a caller without a certificate, with one of another CA, or one that
was too slow - and on the connections Raft dials, when the node that answers shows a
certificate that is not the one of the node that was meant.

## Checking

```sh
make observability-check
```

runs `promtool check rules` and `promtool test rules`; checks that the chart's copy of
the rules is the same file, that every dashboard is JSON of core panels with no remote
asset, and what the chart renders with its monitoring templates on and off; and runs the
test of `internal/adapters/telemetry` that reads the rules, their tests and the
dashboards and fails on a metric the binary's registry does not have, and the one that
holds the list of metrics in `docs/ARCHITECTURE.md` to the registry.
