// Package raftmeta is the outbound adapter for replicated metadata: buckets,
// the object index and the root credential, replicated with hashicorp/raft
// and stored in bbolt. No external database is involved.
//
// Every change is proposed to Raft and takes effect only when the entry has
// been committed and applied; that commit is the single point at which a
// written object becomes visible. A standalone node runs the same code as a
// cluster, with a Raft group of one voter.
package raftmeta

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/adapters/fsutil"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

const (
	nodeFile     = "node.json"
	nodeMagic    = "cactusfs-meta-node"
	nodeVersion  = 1
	raftLogFile  = "raft.db"
	stateFile    = "state.db"
	restoreFile  = "state.db.restore"
	snapshotsDir = "snapshots"

	dirMode            = 0o700
	lockTimeout        = 2 * time.Second
	retainedSnapshots  = 2
	nodeIDSize         = 8
	defaultApplyWait   = 10 * time.Second
	defaultLeaderWait  = 10 * time.Second
	defaultConfirmWait = 2 * time.Second

	clusterCommitTimeout = 10 * time.Millisecond
	raftConnectionPool   = 3
	raftIOTimeout        = 10 * time.Second
)

// Config configures a Store.
type Config struct {
	// Dir is the metadata directory. It is created when missing.
	Dir string
	// Logger receives the adapter's and Raft's log messages.
	Logger *slog.Logger
	// Entropy names a new node. It must be cryptographically secure.
	Entropy io.Reader
	// Timing overrides Raft's timeouts, each field on its own; a field left
	// at zero keeps its default (DefaultTiming, and a commit timeout of
	// 10 ms in a cluster and 50 ms alone). Open refuses a Timing that breaks
	// the rules between them (ADR-0060). Operators set it through the
	// command's settings; tests shorten it.
	Timing Timing
	// NodeID names this node. It is fixed at the first start: when empty a
	// name is generated then, and a later start with another name is
	// refused.
	NodeID string
	// Cluster makes the store a member of a Raft group of several nodes.
	// When nil the node is the only voter of its own group.
	Cluster *Cluster
	// Events, when not nil, receives the events of every applied entry.
	Events ports.EventPublisher
	// Clock gives the time the leader stamps entries with; nil is the
	// system clock.
	Clock ports.Clock

	// seam lets the package's own tests reach into how Raft's stores are
	// guarded. It is unexported, so no caller outside the package can set
	// it, and its zero value is the product's behaviour.
	seam storeSeam
}

// storeSeam holds the hooks the package's tests put around the gate of
// Raft's log and stable store (see gatedStore). Nothing outside a test sets
// them.
type storeSeam struct {
	// wrap, when not nil, wraps what Raft is given in place of the gate,
	// so that a test can hold a call before it enters the gate.
	wrap func(gate raftStore) raftStore
	// park, when not nil, replaces how the gate parks a call that came
	// after Close; it must never return.
	park func()
}

// wallClock is the system clock.
type wallClock struct{}

// Now implements ports.Clock.
func (wallClock) Now() time.Time { return time.Now().UTC() }

// Timing holds the Raft timeouts a caller may override. Each field
// overrides only itself; zero keeps its default.
type Timing struct {
	// Heartbeat is how long a follower goes without hearing from the
	// leader before it stands for election (raft's HeartbeatTimeout).
	Heartbeat time.Duration
	// Election is how long a candidate waits for votes, and the limit of a
	// leadership transfer (raft's ElectionTimeout). At least Heartbeat.
	Election time.Duration
	// LeaderLease is how long a leader keeps leading without hearing from
	// a quorum (raft's LeaderLeaseTimeout). From half of Heartbeat to
	// Heartbeat.
	LeaderLease time.Duration
	// Commit is how long a follower may wait to learn that an entry is
	// committed (raft's CommitTimeout).
	Commit time.Duration
	// LeaderWait is how long an operation waits for the group to have a
	// leader before it fails as unavailable. The default is ten seconds.
	LeaderWait time.Duration
	// TrailingLogs is how many entries stay in the log behind a snapshot;
	// zero keeps Raft's default. A node further behind than that is sent
	// the snapshot instead.
	TrailingLogs uint64
}

// nodeInfo is the content of node.json: the stable identity of this metadata
// node, which Raft's configuration refers to.
type nodeInfo struct {
	Magic         string `json:"magic"`
	FormatVersion int    `json:"format_version"`
	NodeID        string `json:"node_id"`
}

// Store is the replicated metadata store. It implements ports.BucketStore,
// ports.ObjectIndex, ports.RootCredentialStore and ports.ReadinessCheck.
type Store struct {
	nodeID string

	// mu guards the fields below against Close: every operation holds it
	// for reading, so Close waits for operations in flight and later ones
	// are refused instead of meeting a store that is half torn down.
	mu     sync.RWMutex
	closed bool
	root   *os.Root
	fsm    *fsm
	// logs is Raft's log and stable store, gated so that it is never used
	// after Close has closed it.
	logs *gatedStore
	raft *raft.Raft

	logger *slog.Logger
	// leader reaches the leader of the group from a node that is not it;
	// nil when the node is alone.
	leader     LeaderClient
	transport  *raft.NetworkTransport
	leaderWait time.Duration
	// confirmWait bounds one round of asking the voters for their term.
	confirmWait time.Duration
	verifier    verifier
	// readyTerm is the term in which this node, as leader, has made sure
	// its state machine holds everything from earlier terms.
	readyMu   sync.Mutex
	readyTerm uint64
	// supported is the newest entry schema this binary applies; versionOf
	// names the schema an entry needs. Tests replace both to stand in for
	// the binary of a later release.
	supported byte
	versionOf func(entry) byte
	// clock gives the time the leader stamps entries with; clustered says
	// whether other nodes can hold the entry schema back. stamped is the
	// newest time this node has given an entry.
	clock     ports.Clock
	clustered bool
	stampMu   sync.Mutex
	stamped   time.Time
	// stopped is closed when the state machine has stopped.
	stopped  chan struct{}
	stopOnce sync.Once
	// scanRows is how many rows one call of ReadOutbox looks at: outboxScan.
	// Tests lower it.
	scanRows int
}

var (
	_ ports.BucketStore         = (*Store)(nil)
	_ ports.ObjectIndex         = (*Store)(nil)
	_ ports.RootCredentialStore = (*Store)(nil)
	_ ports.TopologyStore       = (*Store)(nil)
	_ ports.NodeRegistry        = (*Store)(nil)
	_ ports.ReadinessCheck      = (*Store)(nil)
)

// Open opens the metadata store in cfg.Dir. The caller must Close the store.
//
// A node on its own creates a single-voter Raft group on first use, and Open
// waits until the node leads it or ctx ends. A member of a cluster starts
// without a group and returns at once: the group is formed with Bootstrap, or
// the node is added to an existing one by its leader.
//
// Open takes the listener of cfg.Cluster: the store closes it when it is
// closed, and Open closes it when it fails, whenever it fails.
func Open(ctx context.Context, cfg Config) (_ *Store, err error) {
	defer func() {
		if err != nil && cfg.Cluster != nil && cfg.Cluster.Listener != nil {
			// Closed already when the transport was made and closed with
			// the store; closing it twice is harmless.
			_ = cfg.Cluster.Listener.Close()
		}
	}()
	// A timing Raft would run badly with is refused before anything is
	// opened or made (ADR-0060 item 4).
	if _, err := cfg.Timing.merged(cfg.Cluster != nil); err != nil {
		return nil, fmt.Errorf("raftmeta.Open: %w", err)
	}
	if err := os.MkdirAll(cfg.Dir, dirMode); err != nil {
		return nil, fmt.Errorf("raftmeta.Open: %w", err)
	}
	root, err := os.OpenRoot(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("raftmeta.Open: %w", err)
	}
	s := &Store{
		root: root, logger: cfg.Logger, leaderWait: cfg.Timing.LeaderWait,
		supported: MetadataVersion, versionOf: versionOf, stopped: make(chan struct{}),
		clock: cfg.Clock, clustered: cfg.Cluster != nil, scanRows: outboxScan,
	}
	if s.clock == nil {
		s.clock = wallClock{}
	}
	if s.leaderWait <= 0 {
		s.leaderWait = defaultLeaderWait
	}
	s.confirmWait = min(s.leaderWait, defaultConfirmWait)
	if err := s.start(ctx, cfg); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("raftmeta.Open: %s: %w", cfg.Dir, err)
	}
	go s.leaveWhenStopped()
	if cfg.Cluster != nil {
		return s, nil
	}
	if err := s.waitForLeadership(ctx); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("raftmeta.Open: %w", err)
	}
	return s, nil
}

// leaveWhenStopped takes the node out of the Raft group when its state
// machine can no longer apply entries. A leader in that condition would hold
// the whole cluster up; this way the others elect a new one. The node stays
// out until it is restarted.
func (s *Store) leaveWhenStopped() {
	<-s.stopped
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.closed {
		_ = s.raft.Shutdown().Error()
	}
}

func (s *Store) start(ctx context.Context, cfg Config) error {
	var err error
	if s.nodeID, err = loadOrCreateNodeID(s.root, cfg.Entropy, cfg.NodeID); err != nil {
		return err
	}
	if s.fsm, err = openFSM(s.root); err != nil {
		return err
	}
	s.fsm.supported = s.supported
	// This node copies the cuts of the backups it holds, and keeps no copy
	// of one it no longer holds (backupcut.go).
	s.fsm.node = s.nodeID
	s.fsm.copies.logger = cfg.Logger
	if err := s.sweepCuts(); err != nil {
		return err
	}
	if events := cfg.Events; events != nil {
		// Events are published for as long as the store lives, not for as
		// long as opening it took.
		ctx := context.WithoutCancel(ctx)
		s.fsm.publish = func(e ports.Event) {
			if err := events.Publish(ctx, e); err != nil {
				// The publisher counts what it drops; a line per event
				// would flood the log of a node that replays a long log.
				cfg.Logger.Debug("event not delivered", slog.String("event_id", e.ID), slog.String("type", e.Type), slog.Any("error", err))
			}
		}
	}
	s.fsm.onFail = func(err error) {
		cfg.Logger.Error("metadata state machine stopped; this node leaves the metadata group until it is restarted", slog.Any("error", err))
		s.stopOnce.Do(func() { close(s.stopped) })
	}
	dir := s.root.Name()
	logs, err := raftboltdb.New(raftboltdb.Options{
		Path:        filepath.Join(dir, raftLogFile),
		BoltOptions: &bbolt.Options{Timeout: lockTimeout},
	})
	if err != nil {
		return fmt.Errorf("open raft log: %w", err)
	}
	s.logs = newGatedStore(logs, cfg.seam.park)
	// stores is what Raft is given: the gate, or a test's wrapper of it.
	var stores raftStore = s.logs
	if cfg.seam.wrap != nil {
		stores = cfg.seam.wrap(s.logs)
	}
	logger := newHCLogger(cfg.Logger.With(slog.String("component", "raft")))
	snapshots, err := raft.NewFileSnapshotStoreWithLogger(dir, retainedSnapshots, logger)
	if err != nil {
		return fmt.Errorf("open snapshot store: %w", err)
	}

	conf, err := raftConfig(s.nodeID, cfg, logger)
	if err != nil {
		return fmt.Errorf("raft config: %w", err)
	}

	var transport raft.Transport
	address := raft.ServerAddress(s.nodeID)
	if c := cfg.Cluster; c != nil {
		// Members of a cluster talk Raft over connections the caller has
		// secured with mutual TLS.
		s.leader = c.Leader
		address = raft.ServerAddress(c.Advertise)
		s.transport = raft.NewNetworkTransportWithConfig(&raft.NetworkTransportConfig{
			Stream:  newStreamLayer(c.Listener, c.Dial, address),
			MaxPool: raftConnectionPool,
			// One request at a time per follower. Raft's pipelined mode sends
			// ahead without waiting; a follower that takes what it is sent and
			// never answers can then block the leader's replication for good,
			// and with it the leader's shutdown.
			MaxRPCsInFlight: 1,
			Timeout:         raftIOTimeout,
			Logger:          logger,
		})
		transport = s.transport
	} else {
		// One voter needs no network. The address is fixed because Raft
		// stores it in its configuration.
		_, transport = raft.NewInmemTransport(address)
	}

	existing, err := raft.HasExistingState(stores, stores, snapshots)
	if err != nil {
		return fmt.Errorf("inspect raft state: %w", err)
	}
	if !existing && cfg.Cluster == nil {
		servers := raft.Configuration{Servers: []raft.Server{{Suffrage: raft.Voter, ID: conf.LocalID, Address: address}}}
		if err := raft.BootstrapCluster(conf, stores, stores, snapshots, transport, servers); err != nil {
			return fmt.Errorf("bootstrap raft: %w", err)
		}
	}
	if err := s.catchUpToSnapshot(snapshots); err != nil {
		return err
	}
	if s.raft, err = raft.NewRaft(conf, s.fsm, stores, stores, snapshots, transport); err != nil {
		return fmt.Errorf("start raft: %w", err)
	}
	logTiming(cfg.Logger, conf)
	return nil
}

// catchUpToSnapshot makes sure the state database is at least as new as the
// newest Raft snapshot. Raft is configured not to restore a snapshot at
// start, because the state database is durable on its own; but then Raft only
// replays the log that follows the snapshot. A state database that is missing
// or older than the snapshot - deleted, or restored from an old copy - would
// come up looking healthy with part of the metadata gone. In that case the
// snapshot is restored first.
func (s *Store) catchUpToSnapshot(snapshots raft.SnapshotStore) error {
	list, err := snapshots.List()
	if err != nil {
		return fmt.Errorf("list snapshots: %w", err)
	}
	if len(list) == 0 {
		return nil
	}
	newest := list[0]
	applied, err := s.fsm.appliedIndex()
	if err != nil {
		return err
	}
	if applied >= newest.Index {
		return nil
	}
	_, source, err := snapshots.Open(newest.ID)
	if err != nil {
		return fmt.Errorf("open snapshot %s: %w", newest.ID, err)
	}
	if err := s.fsm.Restore(source); err != nil {
		return fmt.Errorf("state database is behind snapshot %s and could not be restored from it: %w", newest.ID, err)
	}
	return s.replayCovered(newest.Index)
}

// replayCovered applies the commands up to index - the index of the newest
// snapshot - that the state does not reflect and the log still holds. Raft
// replays only what follows the snapshot. A snapshot that holds less than
// its index claims was taken, before M36 was fixed, by a state machine that
// had stopped: the entries between are in no state and, without this, would
// be skipped for good. A snapshot that holds what it claims leaves nothing
// to apply here, for the entries above its state are those that change no
// state (a no-op, a barrier, a configuration). An entry that fails stops the
// state machine, and the node does not start.
func (s *Store) replayCovered(index uint64) error {
	applied, err := s.fsm.appliedIndex()
	if err != nil {
		return err
	}
	first, err := s.logs.FirstIndex()
	if err != nil {
		return fmt.Errorf("read raft log: %w", err)
	}
	for i := max(applied+1, first); i <= index && first != 0; i++ {
		var log raft.Log
		if err := s.logs.GetLog(i, &log); err != nil {
			if errors.Is(err, raft.ErrLogNotFound) {
				continue
			}
			return fmt.Errorf("read raft log entry %d: %w", i, err)
		}
		if log.Type != raft.LogCommand {
			continue
		}
		if result, ok := s.fsm.Apply(&log).(applyResult); ok && result.fatal {
			return fmt.Errorf("state database is behind snapshot index %d: %w", index, result.err)
		}
	}
	return nil
}

func (s *Store) waitForLeadership(ctx context.Context) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for s.raft.State() != raft.Leader {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting to lead the metadata group: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	// A barrier makes sure every entry committed before this start has been
	// applied before the first read is served.
	if err := s.raft.Barrier(defaultApplyWait).Error(); err != nil {
		return fmt.Errorf("applying committed metadata: %w", translateRaftError(err))
	}
	// A state machine that stopped stops the start: no waiting cures it.
	return s.fsm.stopped()
}

// loadOrCreateNodeID returns the node's identity. The first start fixes it:
// as want when that is given, generated otherwise. A later start that asks
// for another name is refused, because Raft and the drive topology know the
// node by the first.
func loadOrCreateNodeID(root *os.Root, entropy io.Reader, want string) (string, error) {
	data, err := root.ReadFile(nodeFile)
	if err == nil {
		var info nodeInfo
		if err := json.Unmarshal(data, &info); err != nil || info.Magic != nodeMagic || info.NodeID == "" {
			return "", fmt.Errorf("%w: %s is not a node file", domain.ErrIntegrity, nodeFile)
		}
		if info.FormatVersion != nodeVersion {
			return "", fmt.Errorf("%w: node file version %d", domain.ErrUnsupportedFormat, info.FormatVersion)
		}
		if want != "" && want != info.NodeID {
			return "", fmt.Errorf("%w: this metadata directory belongs to node %q, not %q; a node keeps its name",
				domain.ErrInvalidArgument, info.NodeID, want)
		}
		return info.NodeID, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	info := nodeInfo{Magic: nodeMagic, FormatVersion: nodeVersion, NodeID: want}
	if want == "" {
		id := make([]byte, nodeIDSize)
		if _, err := io.ReadFull(entropy, id); err != nil {
			return "", fmt.Errorf("generate node ID: %w", err)
		}
		info.NodeID = "node-" + hex.EncodeToString(id)
	}
	if err := cluster.ValidateNodeID(info.NodeID); err != nil {
		return "", err
	}
	data, err = json.MarshalIndent(info, "", "  ")
	if err != nil {
		return "", err
	}
	if err := fsutil.WriteNewDurable(root, nodeFile, append(data, '\n'), stateFileMode); err != nil {
		return "", err
	}
	return info.NodeID, nil
}

// Close stops Raft and closes the databases. It waits for operations in
// flight; operations that start afterwards fail with domain.ErrShuttingDown.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	var errs []error
	s.stopOnce.Do(func() { close(s.stopped) })
	if s.raft != nil {
		errs = append(errs, s.raft.Shutdown().Error())
	}
	if s.transport != nil {
		errs = append(errs, s.transport.Close())
	}
	if s.logs != nil {
		// Waits for the calls under way; a heartbeat the transport was
		// still answering when Raft stopped cannot reach the closed
		// database (see gatedStore).
		errs = append(errs, s.logs.Close())
	}
	if s.fsm != nil {
		errs = append(errs, s.fsm.close())
	}
	if s.root != nil {
		errs = append(errs, s.root.Close())
	}
	return errors.Join(errs...)
}

// use runs fn while holding the store open. It fails with
// domain.ErrShuttingDown once the store has been closed.
func (s *Store) use(fn func() error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return domain.ErrShuttingDown
	}
	return fn()
}

// NodeID returns the stable identity of this metadata node.
func (s *Store) NodeID() string {
	return s.nodeID
}

// Stopped returns the error that stopped this node's metadata state machine,
// with its whole chain, or nil while it runs. Requests meet a stopped state
// machine as domain.ErrUnavailable, which another node can answer; a node
// that is starting must not wait on it, for nothing but a restart cures it.
func (s *Store) Stopped() error {
	if err := s.fsm.stopped(); err != nil {
		return fmt.Errorf("the metadata state machine of this node stopped: %w", err)
	}
	return nil
}

// Name implements ports.ReadinessCheck.
func (s *Store) Name() string {
	return "metadata"
}

// Check implements ports.ReadinessCheck: the node is ready when its state
// machine is healthy and the metadata group has a leader it knows of. A
// state machine that stopped is reported with its whole cause: the answer is
// this node's, and goes to no proposer.
func (s *Store) Check(context.Context) error {
	return s.use(func() error {
		if err := s.Stopped(); err != nil {
			return err
		}
		if address, _ := s.raft.LeaderWithID(); address == "" {
			return fmt.Errorf("%w: the metadata group has no leader (raft state is %s)", domain.ErrNotLeader, s.raft.State())
		}
		return nil
	})
}

// Snapshot forces a Raft snapshot, which lets the log be truncated.
func (s *Store) Snapshot() error {
	return s.use(func() error {
		if err := s.raft.Snapshot().Error(); err != nil {
			return fmt.Errorf("raftmeta.Snapshot: %w", translateRaftError(err))
		}
		return nil
	})
}

// AppliedIndex returns the index of the last Raft entry reflected in the
// state.
func (s *Store) AppliedIndex() (uint64, error) {
	var index uint64
	err := s.use(func() (err error) {
		index, err = s.fsm.appliedIndex()
		return err
	})
	return index, err
}

// view runs fn in a read transaction on the state, once the state reflects
// everything that was committed before the call: reads are linearizable on
// every node, whether it leads or not.
func (s *Store) view(ctx context.Context, fn func(tx *bbolt.Tx) error) error {
	return s.use(func() error {
		if err := s.consistent(ctx); err != nil {
			return err
		}
		return s.fsm.view(fn)
	})
}

// peek runs fn in a read transaction on the state as it is on this node now.
func (s *Store) peek(fn func(tx *bbolt.Tx) error) error {
	return s.use(func() error { return s.fsm.view(fn) })
}

// propose commits one entry through Raft and returns the state machine's
// result for it.
//
// An error means one of two things, and callers must tell them apart. A plain
// error is a definite "not committed": the entry was refused by the state
// machine or never reached the log. An error wrapping domain.ErrOutcomeUnknown
// means the entry may be in the log and may still take effect, now or after a
// restart; nothing it refers to may be cleaned up.
//
// The entry is written in the schema the cluster writes now, as this node
// knows it - and a node that does not lead may know it a moment late: a
// member whose record was just removed is, to this node, still one that
// understands the newest. The leader then refuses the entry for its schema,
// having logged nothing. This node catches up with the leader and writes the
// entry again, below the schema that was refused: without what a write can
// go without (heldTo), or not at all - and then the error wraps
// domain.ErrUnavailable, as it does when this node knew by itself.
func (s *Store) propose(ctx context.Context, e entry) (applyResult, error) {
	result, _, err := s.proposeHeld(ctx, e)
	return result, err
}

// proposeHeld is propose, and also returns the entry as it was last sent
// (heldTo): what a write went without is not in it. It is the zero entry
// when nothing was sent.
func (s *Store) proposeHeld(ctx context.Context, e entry) (applyResult, entry, error) {
	var (
		result applyResult
		sent   entry
	)
	err := s.use(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Fail-stop: once the state machine cannot apply an entry, no
		// further entry is logged. Entries logged behind one that failed
		// would be reported as errors now and silently applied at the next
		// start.
		if err := s.fsm.health(); err != nil {
			return err
		}
		// limit is the newest schema the leader has not refused. Every
		// refusal lowers it, so there are fewer attempts than schemas.
		limit := s.supported
		for {
			level, err := s.entryVersion()
			if err != nil {
				return err
			}
			level = min(level, limit)
			held := heldTo(e, level)
			version := writtenAt(held, s.versionOf(held), level)
			if version > level {
				return fmt.Errorf("%w: the cluster is being upgraded: this change needs metadata version %d, "+
					"and a node that only understands version %d is still a member", domain.ErrUnavailable, version, level)
			}
			data, err := encodeEntry(held, version)
			if err != nil {
				return err
			}
			sent = held
			err = s.onLeader(ctx,
				func() (err error) {
					result, err = s.apply(ctx, data)
					return err
				},
				func(leaderID string) error {
					raw, err := s.leader.Propose(ctx, leaderID, data)
					if isAboveLevel(err) {
						// Not a leader out of reach, which would be
						// asked the same again: an answer, to act on.
						return &levelRefusal{cause: err}
					}
					if err != nil {
						return err
					}
					if result, err = decodeResult(raw); err != nil {
						// The leader applied the entry; what it answered is lost.
						return fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, err)
					}
					return result.err
				})
			var refused *levelRefusal
			if !errors.As(err, &refused) {
				return err
			}
			// The leader knows the cluster better than this node did.
			// What it knew when it refused, this node knows after
			// catching up; and whatever this node then sees, the schema
			// that was refused is not tried again.
			if err := s.consistent(ctx); err != nil {
				if errors.Is(err, domain.ErrNotLeader) || errors.Is(err, domain.ErrUnavailable) {
					// Nothing was logged, and the caller can try again.
					return fmt.Errorf("%w: the metadata leader refused the entry for its schema and could not be asked again: %s",
						domain.ErrUnavailable, err.Error())
				}
				return err
			}
			limit = version - 1
		}
	})
	return result, sent, err
}

// heldTo returns an entry as it can be written while the cluster is at
// level. Who made a version is something a write can go without: below
// schema 3 a put and a completion are proposed without it and succeed, as
// they did before it was recorded (ADR-0016: nothing is refused that worked
// before). So is who created a bucket, below schema 4 (ADR-0019), and who
// deleted, below schema 5 (ADR-0023) - and nothing else of schema 5. So is
// the time of a sign-in, below schema 14 (ADR-0047): the session is opened
// and no time is recorded, as below level 14 - also when the leader refused
// the entry for its schema after this node had seen level 14. And so is the
// delivery report of an acknowledgement, below schema 18 (ADR-0057).
// Everything else that needs a newer schema is refused instead. The caller's
// entry is not changed.
func heldTo(e entry, level byte) entry {
	// An acknowledgement is made without its delivery report below level
	// 18 (ADR-0057): the report is the audit trail's, the cursor is
	// delivery's, and delivery does not wait for the trail.
	if level < entrySchema18 && e.AckOutbox != nil && e.AckOutbox.Report != nil {
		a := *e.AckOutbox
		a.Report = nil
		e.AckOutbox = &a
	}
	if level < entrySchema14 && e.IAM != nil && !e.IAM.SignedInAt.IsZero() {
		c := *e.IAM
		c.SignedInAt = time.Time{}
		e.IAM = &c
	}
	if level < entrySchema5 && e.DeleteVersion != nil && e.DeleteVersion.By != "" {
		d := *e.DeleteVersion
		d.By = ""
		e.DeleteVersion = &d
	}
	if level < entrySchema4 && e.CreateBucket != nil && e.CreateBucket.CreatedBy != "" {
		b := *e.CreateBucket
		b.CreatedBy = ""
		e.CreateBucket = &b
	}
	if level >= entrySchema3 {
		return e
	}
	if e.PutObject != nil && e.PutObject.CreatedBy != "" {
		v := *e.PutObject
		v.CreatedBy = ""
		e.PutObject = &v
	}
	if e.CompleteUpload != nil && e.CompleteUpload.CreatedBy != "" {
		c := *e.CompleteUpload
		c.CreatedBy = ""
		e.CompleteUpload = &c
	}
	return e
}

// stamp gives an entry the leader's time, once every member applies the
// schema that carries it. The time never goes back on this node, and the
// state machine holds it to the time of the entries before it: a leader with
// a slow clock cannot turn time back.
func (s *Store) stamp(data []byte) ([]byte, error) {
	level, err := s.entryVersion()
	if err != nil {
		return nil, err
	}
	if level < entrySchemaTimed {
		// No entry carries a time yet. (One that claims to, in an entry
		// of the first schema, is not believed when it is applied.)
		return data, nil
	}
	e, err := decodeEntry(data, s.supported)
	if err != nil {
		return nil, err
	}
	s.stampMu.Lock()
	now := s.clock.Now().UTC()
	if now.Before(s.stamped) {
		now = s.stamped
	}
	s.stamped = now
	s.stampMu.Unlock()
	e.At = now
	version := max(data[0], entrySchemaTimed)
	switch e.Type {
	case cmdPutObject, cmdCompleteUpload, cmdPutSubBucket:
		// Once the cluster takes schema 11 the leader writes these in it,
		// as writtenAt does, whatever schema their proposer - which may
		// have seen the cluster a moment behind - wrote them in. What
		// they do (whether a put is given to the transformations of its
		// bucket, whether a sub-bucket is counted) is decided by the
		// state's schema where they are applied (ADR-0043), so this
		// changes nothing they do: it keeps the first entry of schema 11
		// as early as it can be. Only schema 11 is raised so: what a
		// proposer wrote below the schemas before it stays as it was
		// written (ADR-0019, ADR-0023). And so for schema 12, once the
		// cluster takes it (ADR-0039), for 13 (ADR-0046), for 14
		// (ADR-0047), for 15 (ADR-0049), for 16 (ADR-0051), for 17
		// (ADR-0053), for 18 (ADR-0056, ADR-0057), for 19 (ADR-0058) and
		// for 20 (ADR-0059): nothing these do changes there.
		if level >= entrySchema11 {
			version = max(version, min(level, entrySchema20))
		}
	}
	return encodeEntry(e, version)
}

// apply commits an encoded entry on this node, which must be the leader.
// Every entry is logged here, whoever proposed it: an entry the state
// machine could not store is refused first, definitely (admit).
func (s *Store) apply(ctx context.Context, data []byte) (applyResult, error) {
	e, err := decodeEntry(data, s.supported)
	if err != nil {
		return applyResult{}, err
	}
	if err := admit(e); err != nil {
		return applyResult{}, err
	}
	data, err = s.stamp(data)
	if err != nil {
		return applyResult{}, err
	}
	wait := defaultApplyWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = max(time.Until(deadline), time.Millisecond)
	}
	future := s.raft.Apply(data, wait)
	if err := future.Error(); err != nil {
		return applyResult{}, translateRaftError(err)
	}
	applied, ok := future.Response().(applyResult)
	if !ok {
		return applyResult{}, fmt.Errorf("%w: unexpected state machine response", domain.ErrOutcomeUnknown)
	}
	if applied.fatal {
		// The entry is in the log but was not applied; it will be
		// applied when the cause is gone and the node restarts.
		return applyResult{}, fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, applied.err)
	}
	return applied, applied.err
}

// translateRaftError maps a Raft error to a domain error. Only the errors
// Raft returns before an entry is written to the log are definite; for every
// other error the entry may be logged, so the outcome is unknown.
func translateRaftError(err error) error {
	switch {
	case errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipTransferInProgress):
		return fmt.Errorf("%w: %w", domain.ErrNotLeader, err)
	case errors.Is(err, raft.ErrEnqueueTimeout):
		return fmt.Errorf("%w: metadata group is overloaded: %w", domain.ErrNotLeader, err)
	case errors.Is(err, raft.ErrRaftShutdown):
		return fmt.Errorf("%w: %w: %w", domain.ErrOutcomeUnknown, domain.ErrShuttingDown, err)
	case errors.Is(err, raft.ErrLeadershipLost):
		return fmt.Errorf("%w: %w: %w", domain.ErrOutcomeUnknown, domain.ErrNotLeader, err)
	default:
		return fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, err)
	}
}

// CreateBucket implements ports.BucketStore.
func (s *Store) CreateBucket(ctx context.Context, b bucket.Bucket) error {
	// What the state machine would refuse without looking at the state is
	// refused here, and nothing proposed: the first entry of schema 4 ends
	// the way back to the release before, whether it took effect or not.
	if err := bucket.ValidateCreator(b.CreatedBy); err != nil {
		return fmt.Errorf("raftmeta.CreateBucket: %w", err)
	}
	// And a name that cannot be stored: the state machine does not hold a
	// bucket.create to a name - the release of schema 4 does not, and a
	// member that refused where that one applies would part from it - and a
	// name of no bytes, or of more than a key of the state can have, cannot
	// be written at all, which stops every member that meets the entry.
	// Nothing that reaches this store sends one. What a name may consist of
	// is the use case's to judge (bucket.ValidateName); here it is held to
	// its length, where that costs no entry.
	if b.Name == "" || len(b.Name) > bucket.MaxNameLength {
		return fmt.Errorf("raftmeta.CreateBucket: %w: a name of 1 to %d bytes", domain.ErrInvalidBucketName, bucket.MaxNameLength)
	}
	if _, err := s.propose(ctx, entry{Type: cmdCreateBucket, CreateBucket: bucketToRecord(b)}); err != nil {
		return fmt.Errorf("raftmeta.CreateBucket: %w", err)
	}
	return nil
}

// DeleteBucket implements ports.BucketStore.
func (s *Store) DeleteBucket(ctx context.Context, name string) error {
	if _, err := s.propose(ctx, entry{Type: cmdDeleteBucket, DeleteBucket: &deleteBucketCmd{Name: name}}); err != nil {
		return fmt.Errorf("raftmeta.DeleteBucket: %w", err)
	}
	return nil
}

// GetBucket implements ports.BucketStore.
func (s *Store) GetBucket(ctx context.Context, name string) (bucket.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return bucket.Bucket{}, fmt.Errorf("raftmeta.GetBucket: %w", err)
	}
	var record bucketRecord
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bucketsBucket()).Get([]byte(name))
		if raw == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, name)
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("%w: stored bucket: %w", domain.ErrIntegrity, err)
		}
		return nil
	})
	if err != nil {
		return bucket.Bucket{}, fmt.Errorf("raftmeta.GetBucket: %w", err)
	}
	return record.toDomain(), nil
}

// ListBuckets implements ports.BucketStore.
func (s *Store) ListBuckets(ctx context.Context) ([]bucket.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("raftmeta.ListBuckets: %w", err)
	}
	var out []bucket.Bucket
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketsBucket()).ForEach(func(_, raw []byte) error {
			var record bucketRecord
			if err := json.Unmarshal(raw, &record); err != nil {
				return fmt.Errorf("%w: stored bucket: %w", domain.ErrIntegrity, err)
			}
			out = append(out, record.toDomain())
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.ListBuckets: %w", err)
	}
	return out, nil
}

// PutVersion implements ports.ObjectIndex.
func (s *Store) PutVersion(ctx context.Context, v object.Version) (ports.PutResult, error) {
	// A put under the claim of a restore says what only schema 19 can.
	if v.Fence != nil {
		if err := s.belowLevel19(); err != nil {
			return ports.PutResult{}, fmt.Errorf("raftmeta.PutVersion: %w", err)
		}
	}
	result, err := s.propose(ctx, entry{Type: cmdPutObject, PutObject: versionToRecord(v)})
	if err != nil {
		return ports.PutResult{}, fmt.Errorf("raftmeta.PutVersion: %w", err)
	}
	// From here on the version is committed. An answer that cannot be
	// read is not a failure of the put: nothing the version refers to may
	// be removed on the strength of it.
	removed, err := versionOfRecord(result.previous)
	if err != nil {
		return ports.PutResult{}, fmt.Errorf("raftmeta.PutVersion: %w: %w", domain.ErrOutcomeUnknown, err)
	}
	v.Fence = nil
	out := ports.PutResult{Stored: v, Removed: removed, RemovedParts: removedParts(result.previous)}
	// A leader of the previous release does not say what it stored; then
	// the bucket cannot keep versions, and what was proposed is it - less
	// who made it, which such a leader cannot have recorded.
	out.Stored.CreatedBy = ""
	if stored, err := versionOfRecord(result.stored); err != nil {
		return ports.PutResult{}, fmt.Errorf("raftmeta.PutVersion: %w: %w", domain.ErrOutcomeUnknown, err)
	} else if stored != nil {
		out.Stored = *stored
	}
	return out, nil
}

// DeleteObject implements ports.ObjectIndex.
func (s *Store) DeleteObject(ctx context.Context, bucketName, key string, o ports.DeleteOptions) (ports.DeleteResult, error) {
	e := entry{Type: cmdDeleteVersion, DeleteVersion: &deleteVersionCmd{
		Bucket: bucketName, Key: key, MarkerID: o.MarkerID.String(), At: o.At.UTC(), Bypass: o.BypassGovernance,
		// Who deletes is left out while a member does not know schema 5
		// (heldTo); a replica is refused as unavailable until all do.
		By: o.By, Replica: replicaToRecord(o.Replica),
	}}
	if o.Version != nil {
		e.DeleteVersion.VersionRef = o.Version.String()
	}
	if !o.Expect.IsZero() {
		e.DeleteVersion.Expect = o.Expect.String()
	}
	result, err := s.propose(ctx, e)
	// A conditional delete has no form in the first schema: it waits.
	if errors.Is(err, domain.ErrUnavailable) && o.Version == nil && o.Expect.IsZero() && s.versionOf(e) > entrySchemaVersion {
		// While a member of the previous release holds the cluster at the
		// first schema, no bucket keeps versions, and a delete is what it
		// always was.
		if level, levelErr := s.entryVersion(); levelErr == nil && level < entrySchemaTimed {
			unavailable := err
			result, err = s.propose(ctx, entry{Type: cmdDeleteObject, DeleteObject: &deleteObjectCmd{Bucket: bucketName, Key: key}})
			if errors.Is(err, domain.ErrInvalidBucketState) {
				// The bucket keeps versions after all: the request is
				// right and the cluster is not ready for it.
				err = unavailable
			}
		}
	}
	if err != nil {
		return ports.DeleteResult{}, fmt.Errorf("raftmeta.DeleteObject: %w", err)
	}
	removed, err := versionOfRecord(result.previous)
	if err != nil {
		return ports.DeleteResult{}, fmt.Errorf("raftmeta.DeleteObject: %w: %w", domain.ErrOutcomeUnknown, err)
	}
	marker, err := versionOfRecord(result.marker)
	if err != nil {
		return ports.DeleteResult{}, fmt.Errorf("raftmeta.DeleteObject: %w: %w", domain.ErrOutcomeUnknown, err)
	}
	return ports.DeleteResult{Marker: marker, Removed: removed, RemovedParts: removedParts(result.previous)}, nil
}

func versionOfRecord(record *versionRecord) (*object.Version, error) {
	if record == nil {
		return nil, nil
	}
	v, err := record.toDomain()
	if err != nil {
		return nil, fmt.Errorf("%w: stored object version: %w", domain.ErrIntegrity, err)
	}
	return &v, nil
}

// SetBucketVersioning implements ports.BucketStore.
func (s *Store) SetBucketVersioning(ctx context.Context, name string, state bucket.Versioning) error {
	cmd := &versioningCmd{Bucket: name, Status: string(state)}
	if _, err := s.propose(ctx, entry{Type: cmdSetVersioning, SetVersioning: cmd}); err != nil {
		return fmt.Errorf("raftmeta.SetBucketVersioning: %w", err)
	}
	return nil
}

// SetBucketDefaultRetention implements ports.BucketStore.
func (s *Store) SetBucketDefaultRetention(ctx context.Context, name string, d *bucket.DefaultRetention) error {
	cmd := &bucketLockCmd{Bucket: name}
	if d != nil {
		cmd.Default = &retentionRule{Mode: string(d.Mode), Days: d.Days, Years: d.Years}
	}
	if _, err := s.propose(ctx, entry{Type: cmdSetBucketLock, SetBucketLock: cmd}); err != nil {
		return fmt.Errorf("raftmeta.SetBucketDefaultRetention: %w", err)
	}
	return nil
}

// storedVersion returns the version a lock command left behind.
func storedVersion(op string, result applyResult) (object.Version, error) {
	stored, err := versionOfRecord(result.stored)
	if err != nil || stored == nil {
		return object.Version{}, fmt.Errorf("raftmeta.%s: %w: the answer does not say what was stored", op, domain.ErrOutcomeUnknown)
	}
	return *stored, nil
}

// SetRetention implements ports.ObjectIndex.
func (s *Store) SetRetention(
	ctx context.Context, bucketName, key string, ref object.VersionRef, r *object.Retention, bypassGovernance bool,
) (object.Version, error) {
	cmd := &retentionCmd{Bucket: bucketName, Key: key, VersionRef: ref.String(), Bypass: bypassGovernance}
	if r != nil {
		cmd.Mode, cmd.RetainUntil = string(r.Mode), r.Until.UTC()
	}
	result, err := s.propose(ctx, entry{Type: cmdSetRetention, SetRetention: cmd})
	if err != nil {
		return object.Version{}, fmt.Errorf("raftmeta.SetRetention: %w", err)
	}
	return storedVersion("SetRetention", result)
}

// SetLegalHold implements ports.ObjectIndex.
func (s *Store) SetLegalHold(ctx context.Context, bucketName, key string, ref object.VersionRef, on bool) (object.Version, error) {
	cmd := &legalHoldCmd{Bucket: bucketName, Key: key, VersionRef: ref.String(), On: on}
	result, err := s.propose(ctx, entry{Type: cmdSetLegalHold, SetLegalHold: cmd})
	if err != nil {
		return object.Version{}, fmt.Errorf("raftmeta.SetLegalHold: %w", err)
	}
	return storedVersion("SetLegalHold", result)
}

// GetVersion implements ports.ObjectIndex.
func (s *Store) GetVersion(ctx context.Context, bucketName, key string, ref object.VersionRef) (object.Version, error) {
	var version object.Version
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		if tx.Bucket(objectsBucket()).Bucket([]byte(bucketName)) == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		h, err := openHistory(tx, bucketName, false)
		if err != nil {
			return err
		}
		record, _, err := h.find(key, ref.String())
		if err != nil {
			return err
		}
		if record == nil {
			return fmt.Errorf("%w: %s/%s version %s", domain.ErrVersionNotFound, bucketName, key, ref)
		}
		if version, err = record.toDomain(); err != nil {
			return fmt.Errorf("%w: stored object version: %w", domain.ErrIntegrity, err)
		}
		return nil
	})
	if err != nil {
		return object.Version{}, fmt.Errorf("raftmeta.GetVersion: %w", err)
	}
	return version, nil
}

// ScanVersions implements ports.ObjectIndex. The whole scan sees one
// consistent state. The current versions and the others live in two indexes
// in the same key order; the scan walks both and joins them key by key,
// straight from the cursors: a key with a million versions costs what the
// caller looks at, not a million.
func (s *Store) ScanVersions(
	ctx context.Context, bucketName string, start ports.VersionCursor, visit func(object.Version, bool) ports.ScanControl,
) error {
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		if tx.Bucket(objectsBucket()).Bucket([]byte(bucketName)) == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		h, err := openHistory(tx, bucketName, false)
		if err != nil {
			return err
		}
		current := h.current.Cursor()
		var older *bbolt.Cursor
		if h.older != nil {
			older = h.older.Cursor()
		}
		// nextKey returns the smallest object key at or after from that
		// has any version.
		nextKey := func(from string) (string, bool, error) {
			best, found := "", false
			if k, _ := current.Seek([]byte(from)); k != nil {
				best, found = string(k), true
			}
			if older != nil {
				// Encoded keys sort as the keys do; the bare
				// encoding, without its terminator, is where every
				// key from "from" on begins.
				seek := encodeKey(from)
				if k, _ := older.Seek(seek[:len(seek)-2]); k != nil {
					key, _, ok := decodeKey(k)
					if !ok {
						return "", false, fmt.Errorf("%w: stored version key", domain.ErrIntegrity)
					}
					if !found || key < best {
						best, found = key, true
					}
				}
			}
			return best, found, nil
		}
		show := func(record *versionRecord, latest bool) (ports.ScanControl, error) {
			version, err := record.toDomain()
			if err != nil {
				return ports.ScanControl{}, fmt.Errorf("%w: stored object version: %w", domain.ErrIntegrity, err)
			}
			return visit(version, latest), nil
		}

		from, resume := start.Key, start.After
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			key, found, err := nextKey(from)
			if err != nil || !found {
				return err
			}
			// The first version after this key begins here: the key
			// followed by the smallest byte there is.
			from = key + "\x00"
			record, err := readVersion(h.current, key)
			if err != nil {
				return err
			}
			// Where among the versions of this key to begin: at the
			// newest, or right after the one the caller saw last.
			prefix := encodeKey(key)
			var k, raw []byte
			if older != nil {
				k, raw = older.Seek(prefix)
			}
			latest := true
			if resume != nil && key == start.Key {
				switch after, storedKey, err := h.find(key, resume.String()); {
				case err != nil:
					return err
				case after == nil && start.Seq == 0:
					// The version the caller saw last is gone; where
					// it was cannot be told. Go on with the next key.
					resume = nil
					continue
				case after == nil:
					// It is gone, but where it was is known: the
					// versions of the key are in order of their
					// sequence, newest first, and the scan goes on
					// with the first that is older. The current one
					// may be: it took the place of the one that went.
					if record != nil && record.Seq >= start.Seq {
						record = nil
					}
					latest = record != nil
					if k, raw, err = seekPast(older, key, *resume, start.Seq); err != nil {
						return err
					}
				case storedKey == nil:
					// It was the current one: the others follow.
					record, latest = nil, false
				default:
					record, latest = nil, false
					if k, raw = older.Seek(storedKey); k != nil {
						k, raw = older.Next()
					}
				}
			}
			resume = nil
			seek := ""
			if record != nil {
				control, err := show(record, true)
				if err != nil || control.Stop {
					return err
				}
				latest, seek = false, control.SeekTo
			}
			for ; seek <= key && k != nil && bytes.HasPrefix(k, prefix); k, raw = older.Next() {
				record, err := decodeVersion(raw)
				if err != nil {
					return err
				}
				control, err := show(record, latest)
				if err != nil || control.Stop {
					return err
				}
				latest, seek = false, control.SeekTo
			}
			if seek > key {
				from = seek
			}
		}
	})
	if err != nil {
		return fmt.Errorf("raftmeta.ScanVersions: %w", err)
	}
	return nil
}

// seekPast moves a cursor of "versions" to the first version of key after
// where the version ref of sequence seq is, or would be: the next older
// one. It returns nothing when there is no "versions".
func seekPast(older *bbolt.Cursor, key string, ref object.VersionRef, seq uint64) (k, raw []byte, err error) {
	if older == nil {
		return nil, nil, nil
	}
	at, ok := locator(key, ref.String())
	if !ok {
		return nil, nil, fmt.Errorf("%w: version %s", domain.ErrInvalidArgument, ref.String())
	}
	split := len(at) - object.IDSize
	place := binary.BigEndian.AppendUint64(bytes.Clone(at[:split]), ^seq)
	place = append(place, at[split:]...)
	if k, raw = older.Seek(place); bytes.Equal(k, place) {
		k, raw = older.Next()
	}
	return k, raw, nil
}

// GetObject implements ports.ObjectIndex.
func (s *Store) GetObject(ctx context.Context, bucketName, key string) (object.Version, error) {
	if err := ctx.Err(); err != nil {
		return object.Version{}, fmt.Errorf("raftmeta.GetObject: %w", err)
	}
	var version object.Version
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		index := tx.Bucket(objectsBucket()).Bucket([]byte(bucketName))
		if index == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		record, err := readVersion(index, key)
		if err != nil {
			return err
		}
		if record == nil {
			return fmt.Errorf("%w: %s/%s", domain.ErrObjectNotFound, bucketName, key)
		}
		version, err = record.toDomain()
		if err != nil {
			return fmt.Errorf("%w: stored object version: %w", domain.ErrIntegrity, err)
		}
		return nil
	})
	if err != nil {
		return object.Version{}, fmt.Errorf("raftmeta.GetObject: %w", err)
	}
	return version, nil
}

// ScanObjects implements ports.ObjectIndex. The whole scan sees one
// consistent state.
func (s *Store) ScanObjects(
	ctx context.Context, bucketName, start string, visit func(object.Version) ports.ScanControl,
) error {
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		index := tx.Bucket(objectsBucket()).Bucket([]byte(bucketName))
		if index == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		cursor := index.Cursor()
		key, raw := cursor.Seek([]byte(start))
		for key != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			var record versionRecord
			if err := json.Unmarshal(raw, &record); err != nil {
				return fmt.Errorf("%w: stored object version: %w", domain.ErrIntegrity, err)
			}
			version, err := record.toDomain()
			if err != nil {
				return fmt.Errorf("%w: stored object version: %w", domain.ErrIntegrity, err)
			}
			control := visit(version)
			switch {
			case control.Stop:
				return nil
			case control.SeekTo > string(key):
				key, raw = cursor.Seek([]byte(control.SeekTo))
			default:
				key, raw = cursor.Next()
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("raftmeta.ScanObjects: %w", err)
	}
	return nil
}

// GetRootCredential implements ports.RootCredentialStore.
func (s *Store) GetRootCredential(ctx context.Context) (iam.RootCredential, error) {
	if err := ctx.Err(); err != nil {
		return iam.RootCredential{}, fmt.Errorf("raftmeta.GetRootCredential: %w", err)
	}
	var record rootRecord
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		raw := tx.Bucket(iamBucket()).Get(rootKey())
		if raw == nil {
			return domain.ErrNotBootstrapped
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("%w: stored root credential: %w", domain.ErrIntegrity, err)
		}
		return nil
	})
	if err != nil {
		return iam.RootCredential{}, fmt.Errorf("raftmeta.GetRootCredential: %w", err)
	}
	return record.toDomain(), nil
}

// SetRootCredential implements ports.RootCredentialStore.
func (s *Store) SetRootCredential(ctx context.Context, c iam.RootCredential) error {
	if _, err := s.propose(ctx, entry{Type: cmdSetRoot, SetRoot: rootToRecord(c)}); err != nil {
		return fmt.Errorf("raftmeta.SetRootCredential: %w", err)
	}
	return nil
}

// IsDataReferenced implements ports.ObjectIndex.
func (s *Store) IsDataReferenced(ctx context.Context, dataID object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("raftmeta.IsDataReferenced: %w", err)
	}
	var referenced bool
	err := s.use(func() error {
		// A stopped state machine has entries in the log that it has not
		// applied. Their data looks unreferenced now and will be referenced
		// after a restart, so no answer is given at all.
		if err := s.fsm.health(); err != nil {
			return err
		}
		// The answer must include every version committed before the
		// question was asked, on whichever node committed it.
		if err := s.consistent(ctx); err != nil {
			return err
		}
		return s.fsm.view(func(tx *bbolt.Tx) error {
			// A package of a share that has not ended is referenced by its
			// record (ADR-0051): no version names it. Data a backup's
			// hold keeps is referenced by the hold (ADR-0058).
			referenced = tx.Bucket(dataBucket()).Get(dataID[:]) != nil || shareReferences(tx, dataID) || heldForBackup(tx, dataID)
			return nil
		})
	})
	if err != nil {
		return false, fmt.Errorf("raftmeta.IsDataReferenced: %w", err)
	}
	return referenced, nil
}

// GetTopology implements ports.TopologyStore.
func (s *Store) GetTopology(ctx context.Context) (cluster.Topology, error) {
	if err := ctx.Err(); err != nil {
		return cluster.Topology{}, fmt.Errorf("raftmeta.GetTopology: %w", err)
	}
	var topology cluster.Topology
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		topology, err = readTopology(tx)
		return err
	})
	if err != nil {
		return cluster.Topology{}, fmt.Errorf("raftmeta.GetTopology: %w", err)
	}
	return topology, nil
}

// SetTopology implements ports.TopologyStore.
func (s *Store) SetTopology(ctx context.Context, t cluster.Topology) error {
	if _, err := s.propose(ctx, entry{Type: cmdSetTopology, SetTopology: topologyToRecord(t)}); err != nil {
		return fmt.Errorf("raftmeta.SetTopology: %w", err)
	}
	return nil
}
