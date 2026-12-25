# ADR-0060: Configurable Raft timing

- **Status:** proposed (2026-12-25, PLAN BT.0; Goal BT). Nothing is built yet; to be
  accepted as built at PLAN BT.5.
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
   - T from 100 ms to 3 s;
   - E from T to 3 s (so setting only T above 1 s is refused until E is raised with it; the
     message says so);
   - L from T/2 to T, and at least 50 ms. The floor T/2 is today's ratio: heartbeats come
     every T/10 to T/5 and a failed send backs off up to T/2, so a lease shorter than that
     makes a healthy leader step down over and over - the "never keeps a leader" threat.

   Why 3 s: a dead leader is noticed within about 3T = 9 s, inside the 10 s an operation
   waits for a leader (`defaultLeaderWait`, `store.go`); a split vote adds E to 2E. A single
   voter's first election after a restart takes T to 2T = at most 6 s, inside the 30 s
   `metadataStartTimeout`. A leadership hand-over at shutdown waits at most 2E = 6 s after
   the 30 s HTTP drain: 36 s, inside compose's `stop_grace_period: 40s` and the chart's
   grace (drain + shutdown + 10 s). These bounds are the stricter reading (open question
   188).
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
   duplicate deliveries, replication attempts or share mails. With the defaults (L 500 ms,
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
   `L(i) <= min_j T(j)` at every moment:
   - to raise: first every node's heartbeat and election (one node at a time), then every
     node's lease;
   - to lower: first every node's lease, then the heartbeats and elections.

   raft's `ReloadConfig` is not used (it cannot change the lease).
8. **Standalone** uses the same settings; a single voter waits T to 2T for its first
   election after every restart (at most 6 s at the cap, inside the 30 s start limit).
9. **Observability:** the effective timing (heartbeat, election, lease, commit), read from
   the `raft.Config` actually used, is logged once at Raft start; each node's values and
   their source are in the settings API. No new metric (`cactusfs_raft_term` already shows
   elections).
10. **Deployments:** compose passes the three variables through as `${VAR:-}`; the chart
    takes them in `extraEnv` (documented in its README).
11. **Guidance for loaded hosts:** raise heartbeat and election to 2 s on every node, one
    node at a time; then raise the lease to 1 s on every node.

## Consequences

- Nothing changes unless a variable is set.
- Operators trade failover speed for steadiness: a longer heartbeat detects a dead leader
  later (up to about 3T); a longer lease keeps a cut-off leader accepting proposals that
  then fail for longer.
- A misconfiguration on one node is refused at start; a difference across nodes is shown
  as needing action.
- Rolling back to an older binary ignores the variables and returns to the defaults: safe
  if every node's lease is then back at 500 ms (a mixed state follows item 7's order).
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
