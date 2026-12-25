package raftmeta

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"

	"github.com/albievan/cactusfs/internal/domain"
)

// The bounds of the Raft timing an operator may give (ADR-0060 item 3).
//
// MaxTiming caps the heartbeat, the election and the leader lease: a follower
// notices a dead leader within about three heartbeats, and an election round
// that is refused or split adds up to two elections, so a failover takes up
// to 3T + 2E = 10 s at the cap - the ten seconds an operation waits for a
// leader; operations may fail as unavailable during one. A single voter's
// first election takes at most two heartbeats, 4 s, inside the start limit;
// a hand-over at shutdown waits at most two elections, 4 s.
//
// MinHeartbeat and MinLeaderLease are the floors of the settings. They are
// enforced where the settings are read (cmd/cactusfs), not on a Timing: the
// package's and the command's tests run Raft faster than an operator may,
// through a Timing no operator can reach. The rules between the three and the
// cap are enforced on every Timing (Open).
const (
	MinHeartbeat   = 100 * time.Millisecond
	MinLeaderLease = 50 * time.Millisecond
	MaxTiming      = 2 * time.Second
)

// standaloneCommitTimeout is the commit timeout of a node on its own:
// hashicorp/raft v1.8.0's default, written here so that an upgrade of the
// library does not move it unseen (TestDefaultTimingIsRaftsDefault).
const standaloneCommitTimeout = 50 * time.Millisecond

// DefaultTiming returns the heartbeat, election and leader lease timeouts a
// node runs with when it is given none: 1 s, 1 s and 500 ms, which are
// hashicorp/raft v1.8.0's defaults and what every release before ADR-0060 ran
// with. They are literals, so that a Raft upgrade that moves its own defaults
// fails a test instead of changing how the cluster behaves.
//
// Commit, LeaderWait and TrailingLogs are zero: their defaults depend on the
// mode (a commit timeout of 10 ms in a cluster, 50 ms alone) or live
// elsewhere (Open).
func DefaultTiming() Timing {
	return Timing{
		Heartbeat:   1000 * time.Millisecond,
		Election:    1000 * time.Millisecond,
		LeaderLease: 500 * time.Millisecond,
	}
}

// merged returns t with every timeout it leaves at zero taken from the
// defaults - each field on its own - and checks the result. clustered
// chooses the default commit timeout. LeaderWait and TrailingLogs are passed
// through as they are; their zero means a default where they are used.
func (t Timing) merged(clustered bool) (Timing, error) {
	if t.Heartbeat < 0 || t.Election < 0 || t.LeaderLease < 0 || t.Commit < 0 {
		return Timing{}, fmt.Errorf("%w: raft timing: heartbeat %s, election %s, leader lease %s, commit %s: must not be negative",
			domain.ErrInvalidArgument, t.Heartbeat, t.Election, t.LeaderLease, t.Commit)
	}
	out := DefaultTiming()
	out.LeaderWait, out.TrailingLogs = t.LeaderWait, t.TrailingLogs
	out.Commit = standaloneCommitTimeout
	if clustered {
		// A follower learns that an entry is committed with the leader's
		// next message, at the latest after this long. Every read on a
		// node that does not lead waits for that, so it is kept short;
		// the price is more frequent heartbeats on an idle cluster.
		out.Commit = clusterCommitTimeout
	}
	if t.Heartbeat > 0 {
		out.Heartbeat = t.Heartbeat
	}
	if t.Election > 0 {
		out.Election = t.Election
	}
	if t.LeaderLease > 0 {
		out.LeaderLease = t.LeaderLease
	}
	if t.Commit > 0 {
		out.Commit = t.Commit
	}
	if err := out.check(); err != nil {
		return Timing{}, err
	}
	return out, nil
}

// check applies the rules of ADR-0060 item 3 that hold for every Timing: none
// of the three timeouts above MaxTiming, the election at least the heartbeat,
// and the leader lease between half the heartbeat and the heartbeat. Half the
// heartbeat is the floor because a leader sends heartbeats every tenth to
// fifth of it and backs off up to half of it after a failed send: a shorter
// lease makes a healthy leader step down over and over.
func (t Timing) check() error {
	switch {
	case t.Heartbeat > MaxTiming || t.Election > MaxTiming || t.LeaderLease > MaxTiming:
		return fmt.Errorf("%w: raft timing: heartbeat %s, election %s, leader lease %s: none may be longer than %s",
			domain.ErrInvalidArgument, t.Heartbeat, t.Election, t.LeaderLease, MaxTiming)
	case t.Election < t.Heartbeat:
		return fmt.Errorf("%w: raft timing: election %s is shorter than heartbeat %s",
			domain.ErrInvalidArgument, t.Election, t.Heartbeat)
	case t.LeaderLease > t.Heartbeat:
		return fmt.Errorf("%w: raft timing: leader lease %s is longer than heartbeat %s",
			domain.ErrInvalidArgument, t.LeaderLease, t.Heartbeat)
	case 2*t.LeaderLease < t.Heartbeat:
		return fmt.Errorf("%w: raft timing: leader lease %s is shorter than half the heartbeat %s",
			domain.ErrInvalidArgument, t.LeaderLease, t.Heartbeat)
	}
	return nil
}

// raftConfig returns the Raft configuration of the node nodeID: Raft's
// defaults, with the timing of cfg merged in field by field and checked, and
// with what the store needs of Raft. It opens nothing, and logs nothing; the
// logger is the one Raft writes through.
func raftConfig(nodeID string, cfg Config, logger hclog.Logger) (*raft.Config, error) {
	timing, err := cfg.Timing.merged(cfg.Cluster != nil)
	if err != nil {
		return nil, err
	}
	conf := raft.DefaultConfig()
	conf.LocalID = raft.ServerID(nodeID)
	conf.Logger = logger
	// The state database is durable on its own. Restoring the latest
	// snapshot over it at every start would move it back in time.
	conf.NoSnapshotRestoreOnStart = true
	conf.HeartbeatTimeout, conf.ElectionTimeout = timing.Heartbeat, timing.Election
	conf.LeaderLeaseTimeout, conf.CommitTimeout = timing.LeaderLease, timing.Commit
	if timing.TrailingLogs > 0 {
		conf.TrailingLogs = timing.TrailingLogs
	}
	return conf, nil
}

// logTiming writes the timing Raft runs with, read from the configuration it
// was given, once at its start (ADR-0060 item 9).
func logTiming(logger *slog.Logger, conf *raft.Config) {
	logger.Info("raft timing",
		slog.Duration("heartbeat_timeout", conf.HeartbeatTimeout),
		slog.Duration("election_timeout", conf.ElectionTimeout),
		slog.Duration("leader_lease_timeout", conf.LeaderLeaseTimeout),
		slog.Duration("commit_timeout", conf.CommitTimeout))
}
