# ADR-0060: Configurable Raft timing

- **Status:** accepted (2026-12-25, PLAN BT.5; Goal BT), as built below. Proposed
  2026-12-25 (PLAN BT.0).
- **Deciders:** Albie (the goal, 2026-12-24), Claude (the design).
- **Builds on:** ADR-0003 (metadata in Raft and bbolt), ADR-0005 (the cluster: the commit
  timeout of 10 ms), ADR-0022 (settings: one declaration, scope, source, mismatches).
- **Amends:** ADR-0005 (its Raft timers become settings; their defaults do not change).
- **No entry schema, no on-disk change, no contract change, no new dependency.** Raft's
  own configuration in the log holds only the servers; the settings reach the admin API
  through the generic settings list.

## Context

PLAN BJ.11: on the gate host, at a load average near 30 and under `-race`, leaders logged
"failed to contact quorum of nodes, stepping down"; one PutObject failed with "leadership
lost while committing log"; tests that rotate nothing failed the same way. Production runs
hashicorp/raft v1.8.0's `DefaultConfig()` (heartbeat 1 s, election 1 s, leader lease
500 ms; commit timeout 10 ms in a cluster, 50 ms standalone) and an operator has no way to
change it: `serverConfig.raftTiming` exists only for tests. Virtualised or oversubscribed
hosts can stall for 500 ms. Albie, 2026-12-24: "Make it configurable" -
`CACTUSFS_RAFT_*` settings with today's values as the defaults.

What each timer does in hashicorp/raft v1.8.0:

- **HeartbeatTimeout (T)** is a follower's failure detector. Its timer fires after a
  random T to 2T (`raft.go:164`) and re-arms while the last contact is younger than T
  (`raft.go:215-223`), so a dead leader is noticed up to about 3T after its last contact.
  An idle leader sends heartbeats every T/10 to T/5 (`replication.go:402`, last contact
  set at 427); after a failed send, replication backs off for up to T/2
  (`replication.go:413`).
- **LeaderLeaseTimeout (L)**: the leader checks its lease on a timer (`raft.go:678`,
  `935-948`) and steps down when no quorum has been in contact within L
  (`raft.go:1055-1076`) - BJ.11's 500 ms.
- **ElectionTimeout (E)** is a candidate's wait, random E to 2E when votes split, and a
  leadership transfer's limit (`raft.go:310, 729, 750`).
- `ValidateConfig` (`config.go:346-389`): each of the three at least 5 ms, commit at least
  1 ms, L at most T, E at least T.

On a loaded host the knobs that matter are T and L.

## Decision

1. **Three settings**, group `cluster`, kind `plain`, scope `cluster`, each a variable and a
   flag (`Flag: true`), durations:

   | Setting (flag) | Variable | Default |
   |---|---|---|
   | `--raft-heartbeat-timeout` | `CACTUSFS_RAFT_HEARTBEAT_TIMEOUT` | `1s` |
   | `--raft-election-timeout` | `CACTUSFS_RAFT_ELECTION_TIMEOUT` | `1s` |
   | `--raft-leader-lease-timeout` | `CACTUSFS_RAFT_LEADER_LEASE_TIMEOUT` | `500ms` |

   `raftmeta.DefaultTiming()` holds these as literals. A test asserts both that it equals
   1s / 1s / 500ms and that raft's `DefaultConfig()` still does, so a raft upgrade that
   moves its defaults fails a test instead of changing behaviour. An empty variable keeps
   the default.
2. **Not exposed:** the commit timeout (a read-latency knob, not a failure detector),
   snapshot interval and threshold, trailing logs, MaxAppendEntries, pre-vote.
3. **Bounds on one node, refused at start** with every variable involved named in the
   message:
   - T from 100 ms to 2 s;
   - E from T to 2 s (so setting only T above 1 s is refused until E is raised with it; the
     message says so);
   - L from T/2 to T, and at least 50 ms. The floor T/2 is today's ratio: heartbeats come
     every T/10 to T/5 and a failed send backs off up to T/2, so a lease shorter than that
     makes a healthy leader step down over and over - the "never keeps a leader" threat.

   Why 2 s (lowered from the proposed 3 s at review, 2026-12-25): a dead leader is noticed
   within about 3T, and an election round adds E to 2E when the first candidate is refused
   (a voter that still knows a leader rejects votes) or votes split - a failover takes up
   to 3T + 2E. At 3 s that is about 15 s, beyond the 10 s an operation waits for a leader
   (`defaultLeaderWait`, `store.go`); at 2 s it is about 10 s, so **at the cap operations
   may fail as unavailable during a failover** (with the defaults it is about 5 s). A
   single voter's first election after a restart takes T to 2T = at most 4 s, inside the
   30 s `metadataStartTimeout`. A leadership hand-over at shutdown waits at most 2E = 4 s
   after the 30 s HTTP drain: 34 s, inside compose's `stop_grace_period: 40s` and the
   chart's grace (drain + shutdown + 10 s). These bounds are the stricter reading (open
   question 188).
4. **One field at a time.** raftmeta's `Timing` overrides each field only when it is set
   (today it overrides all four together, and a lease alone would leave the commit timeout
   at 0, which raft refuses). Precedence in `cmd`: the tests' `raftTiming`, then the
   settings, then raftmeta's defaults. **The merged `Timing` is validated** with the rules
   of item 3 in raftmeta before `NewRaft` (a wrapped error, nothing opened), not only the
   settings in `validate()`; `raft.ValidateConfig` stays as a further net.
5. **Agreement across nodes, and the rule that matters: every node's lease is at most the
   smallest heartbeat of any voter** (`L(i) <= min_j T(j)`). Background work runs on the
   node that believes it leads (`IsLeader`, `raft.State() == Leader`: the share sweeper,
   usage, replication, notification delivery and others). A cut-off leader keeps believing
   until its own lease runs out, while its peers elect after their heartbeat (T to 3T). If
   one node's lease outlasts another's heartbeat, two nodes can run that work at once:
   duplicate deliveries or replication attempts (not share mails: see As built 7). With the defaults (L 500 ms,
   T 1 s) that window cannot open, and the rule keeps it shut. A node cannot know its
   peers' values at start, so a difference is not refused; `SettingMismatches` reports it,
   and a difference in `raft-leader-lease-timeout` or `raft-heartbeat-timeout` is shown as
   needing action, not as cosmetic. Whether every `IsLeader` worker is idempotent under
   overlap is open question 189 (audited at BT.1).
6. **Safety of commits and reads does not depend on these timers.** A commit needs a
   majority; a read uses a read index that a majority of voters confirm
   (`consistent` -> `readIndexLocal` -> `confirmLeadership`, `cluster.go`), not raft's
   lease; nothing calls `VerifyLeader` or `LastContact`. A longer lease can only delay a
   cut-off leader stepping down - writes sent to it fail as unavailable - and never causes
   a stale read. Side effects of leader-only work are the exception of item 5.
7. **Start-time only**, changed by a rolling restart, one node at a time, keeping
   `L(i) <= min_j T(j)` at every moment. Each node is given its new heartbeat, election and
   lease together in the same roll: item 3 refuses a heartbeat without a lease of at least
   half of it, so the timers cannot move one at a time. While nodes of the old and the new
   values run side by side:
   - when raising, the new lease is at most the old heartbeat;
   - when lowering, the old lease is at most the new heartbeat.

   With the lease half the heartbeat, one roll at most doubles or halves the heartbeat
   (1s/1s/500ms -> 2s/2s/1s is one roll); a larger change takes several rolls. (The order
   proposed first - every heartbeat and election, then every lease - is refused by item 3:
   heartbeat 2 s beside the default lease of 500 ms breaks lease >= T/2.)

   raft's `ReloadConfig` is not used (it cannot change the lease).
8. **Standalone** uses the same settings; a single voter waits T to 2T for its first
   election after every restart (at most 4 s at the cap, inside the 30 s start limit).
9. **Observability:** the effective timing (heartbeat, election, lease, commit), read from
   the `raft.Config` actually used, is logged once at Raft start; each node's values and
   their source are in the settings API. No new metric (`cactusfs_raft_term` already shows
   elections).
10. **Deployments:** compose passes the three variables through as `${VAR:-}`; the chart
    takes them in `extraEnv` (documented in its README).
11. **Guidance for loaded hosts:** in one roll, one node at a time, give every node
    heartbeat 2 s, election 2 s and lease 1 s.

## Consequences

- Nothing changes unless a variable is set.
- Operators trade failover speed for steadiness: a longer heartbeat detects a dead leader
  later (up to about 3T); a longer lease keeps a cut-off leader accepting proposals that
  then fail for longer.
- A misconfiguration on one node is refused at start; a difference across nodes is shown
  as needing action.
- Rolling back to an older binary ignores the variables and returns to the defaults
  (1s/1s/500ms). That is itself a roll under item 7's rule: safe when it is one roll from
  the values set (every set lease at most 1 s); otherwise first bring the timers back to
  within one roll of the defaults, then roll back.
- An older node in a rolling upgrade does not know the settings; `SettingMismatches`
  reports it only when another node holds a chosen value.
- A raft upgrade that changes `ValidateConfig` or what the timers mean needs this ADR
  revisited; the pinned test catches only the defaults.

## Alternatives considered

- **One "slow hosts" switch:** too coarse.
- **Every raft knob:** more risk, no evidence of need.
- **Refusing a node whose timing differs:** it cannot know its peers at start, and it
  would block rolling changes.
- **Live reload:** raft cannot reload the lease.
- **Relaxing only the tests' timing:** Albie asked for production; the tests' checks stay
  as they are (BJ.11).

## Tests

PLAN BT.1 (raftmeta: per-field override, pinned defaults, refusal at open, start log),
BT.2 (settings table tests, precedence, help golden, settings documents), BT.3 (compose and
chart passthrough), BT.4 (`TestSettingsOfEveryNode`: chosen values elect and serve, a mismatch is listed, and
with those values a stopped leader is replaced and a PutObject served within the leader
wait), BT.6 (the gate and `make test-chaos`).

## As built (PLAN BT.1 to BT.5, 2026-12-25)

1. **raftmeta** (`internal/adapters/raftmeta/timing.go`, `store.go`). `DefaultTiming()`
   returns the literals 1s / 1s / 500ms; `TestDefaultTimingIsRaftsDefault` pins them and
   `raft.DefaultConfig()`'s heartbeat, election, lease and commit timeout (50 ms). The
   bounds are exported (`MinHeartbeat`, `MinLeaderLease`, `MaxTiming`) for the command to
   use. `Timing.merged` takes each field that is not zero and the default for the rest -
   the commit timeout 10 ms in a cluster, 50 ms alone - and `raftConfig(nodeID, cfg,
   logger)` builds the `raft.Config` from it (a pure function, tested by
   `TestTimingReachesRaftConfig`). `Open` merges and checks the timing first, before the
   directory is made or anything opened, and refuses a bad one with a wrapped
   `domain.ErrInvalidArgument` (`TestAnInvalidTimingIsRefusedAtOpen`: nothing made, the
   listener closed). After `NewRaft` the node logs `"raft timing"` once with the
   heartbeat, election, lease and commit timeout of the `raft.Config` used
   (`TestTheEffectiveTimingIsLoggedAtStart`).
2. **Where each bound is enforced.** The command (`validateRaftTiming` in
   `cmd/cactusfs/config.go`) enforces all of item 3 on the settings, naming every variable
   a rule involves. `raftmeta.Open` enforces on every merged `Timing` the relations
   (election at least the heartbeat; lease from half the heartbeat to the heartbeat) and
   the 2 s cap, not the floors of 100 ms and 50 ms: the package's and the command's tests
   run Raft at 50 ms through a `Timing` no operator can reach (the unexported
   `raftTiming`), and every existing test passes unchanged. In production the merged
   timing is the settings', which the command has checked whole.
3. **cmd** (`config.go`, `settings.go`, `node.go`). Three settings as decided, defaults
   taken from `DefaultTiming()`; `metaTiming()` gives the store each non-zero field of the
   tests' `raftTiming` over its setting (`TestRaftTimingReachesTheStore`);
   `TestRaftTimingSettings` covers defaults, empty variables, environment, flag over
   environment, every bound at and past its edge, a heartbeat raised alone, a lease below
   half the heartbeat and below 50 ms, and malformed values. The help golden, README,
   ARCHITECTURE and `deploy/cactusfs.env.example` are regenerated (`make settings-docs`).
4. **Mismatches need no contract change.** Every mismatch `GET /api/v1/settings` reports
   is already one the console shows as a warning ("These settings must be the same on
   every node and are not"); there is no cosmetic tier. A difference in
   `raft-heartbeat-timeout` or `raft-leader-lease-timeout` is listed like any setting of
   scope `cluster`, so it is shown as needing action without a new field. A check of the
   rule `L(i) <= min_j T(j)` itself, rather than of any difference, is not built.
5. **Deployments.** Compose passes the three as `${VAR:-}` in `x-environment`, and its
   `.env.example` lists them; the chart's README shows the three in one `extraEnv` block
   and the rule of item 7. `TestRaftTimingReachesTheDeployments` (cmd, beside
   `TestDeploymentVariablesAreSettings`, which already holds compose, its example and the
   chart to the settings) asserts all three; it sits in `cmd/cactusfs` rather than
   `test/deploy`, whose tests are the deployment script's harness.
6. **Integration.** `TestSettingsOfEveryNode` runs the cluster with heartbeat 1500ms,
   election 1500ms and lease 1s on every node and lease 1500ms on node4 (which does not vote, and
   whose lease is still no longer than any heartbeat): every node shows the values with
   source `environment`, the mismatches list `raft-leader-lease-timeout` beside
   `gc-grace`, every node's log has the `raft timing` line with its values, and the
   leader is killed (SIGKILL, no hand-over) and a PutObject through node4 is served by a
   new leader within the 10 s leader wait (worst case 3T + 2E = 4.5 s + 3 s = 7.5 s; the
   clock starts before the kill). A node whose lease is longer than its heartbeat
   refusing to start is a unit test (`TestRaftTimingSettings`, "lease longer than the heartbeat"
   at the default heartbeat and "lease longer than a raised heartbeat" at 1500ms):
   the harness has no helper for a node that fails to start.
7. **Question 189: every `IsLeader` worker under overlap** (audit of `cmd/` and
   `internal/`, 2026-12-25; nothing changed). Two facts bound the overlap. A leader cut
   off from its quorum *commits nothing*: every proposal needs a majority. And it *reads
   nothing new*: every store read a worker makes goes through `view` -> `consistent` ->
   `readIndexLocal`, which needs a majority of voters to confirm the term (the one local
   read, `BucketUsages`, serves the quota pre-check and the usage counter's
   `uncounted`, where it follows a consistent `ListBuckets` that fails on a cut-off
   leader). So during the
   overlap a stale leader can only finish what it read before it was cut off.

   | Worker (wired in) | What it does while `IsLeader` | If two nodes run it at once |
   |---|---|---|
   | Delivery worker (`app.DeliveryWorker`, `node.go`): notifications, the audit trail to targets, replication, name transformations | reads the outbox (consistent), checks `IsLeader` before each item, acknowledges through Raft | Items of a batch already read can be sent by both nodes; the stale one's acknowledgement cannot commit, so the new leader sends them again from the committed cursor. At-least-once, as when a leader crashes between a send and its acknowledgement: webhooks carry `X-Cactusfs-Event-Id`, NATS `Nats-Msg-Id` (JetStream dedupes), replication is idempotent by version ID (the other site takes the same bytes again, refuses others). The stale node's extra send has no delivery record in the audit trail (ADR-0057's report rides the acknowledgement). A transformation's copy is a write through Raft: it cannot commit; its shards are collected |
   | Resync worker (`app.ResyncWorker`) | walks versions (consistent), sends through the replicator, which asks the other site first, stores the cursor through Raft | Versions in flight of one pass may be sent by both; the other site has them already or takes the same bytes; the cursor of the stale node does not commit |
   | Target tests (`app.TargetTestRunner`, `leaderTester`) | reads the target (consistent), sends one test message on the caller's request | A test already past the read can send its message; the per-node admission limits are in memory, so two nodes admit up to twice as many for the moment. Caller-initiated, never repeated by itself |
   | Status answers (`leaderDelivery`, `leaderTransforms`) | answer from the in-memory state of this node's delivery worker | A stale leader may answer a stale status until its lease ends. Read only |
   | Publishers (`publishers.tidy`) | closes every publisher when the node does not lead | Local resources only |
   | Usage counter (`app.UsageCounter`) | `uncounted` lists the buckets (`ListBuckets`, consistent) and reads their records with `BucketUsages` from the local copy (`internal/app/quota.go`); then walks a bucket and proposes its correction through Raft | On a cut-off leader the consistent `ListBuckets` fails first, so the local read is never reached; a correction already under way cannot commit |
   | Scrubber (`app.Scrubber`) and its healer | lists objects (consistent), heals what is damaged | Listing fails on the stale node; a heal already under way rewrites shards from verified data in one step - the same bytes the other node would write, and what heal-on-read, which runs on every node, already allows. The healer keeps what it rebuilt when it cannot tell (its index reads fail) |
   | Lifecycle worker (`app.LifecycleWorker`) | deletes and aborts through the object service | Through Raft: cannot commit |
   | Share sweeper (`app.ShareSweeper`) | proposes expiries and purges, then discards the packages the committed entry ended | Nothing commits, so nothing is discarded. It sends no mail: share mails go out on the sender's request, on any node (item 5's "share mails" was wrong) |
   | Session and idempotency sweep (`node.sweepSessions`) | proposes the removal of ended sessions and old answers | Cannot commit |
   | Topology at formation (`node.surveyDrives`) | records the drives of a new cluster through Raft | Cannot commit |

   Result: no worker can do harm that outlives the overlap; the visible effect is
   at-least-once delivery of what was already in flight - duplicate notifications,
   audit records sent to a target, replicated versions and one test message - which
   consumers already dedupe, plus a stale status answer. Keeping every lease at most
   every heartbeat keeps the window shut; a mismatch is shown. Open question 189 asks
   whether to accept this (the default) or to fence leader-only sends with a term check.

