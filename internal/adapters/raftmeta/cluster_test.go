package raftmeta

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/tagging"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// testCluster is a Raft group of stores in one process. They talk Raft over
// loopback TCP and reach the leader through direct calls, so that a test can
// cut a node off or make a call fail at a chosen point.
type testCluster struct {
	t    *testing.T
	base string

	mu      sync.Mutex
	stores  map[string]*Store
	members map[string]Member
	// sockets hold the Raft address of every node from its first start to
	// the end of the test, through every stop (see heldSocket).
	sockets map[string]*heldSocket
	events  map[string]*recorder
	// down nodes cannot be reached by the others through the leader client.
	down map[string]bool
	// afterPropose, when set, replaces the error of a forwarded proposal
	// after the leader has processed it.
	afterPropose func(error) error
	// deaf nodes do not answer when asked for their term, though Raft
	// itself still reaches them.
	deaf map[string]bool
	// newer names the nodes that run the binary of the next release, older
	// those that run the binary of the release of entry schema 2, and
	// schema3 those that run the binary of the release of entry schema 3,
	// schema4 those that run the binary of the release of entry schema 4,
	// and schema5 those that run the binary of the release of entry schema
	// 5, the one before this.
	newer   map[string]bool
	older   map[string]bool
	schema3 map[string]bool
	schema4 map[string]bool
	schema5 map[string]bool
	// schema6 those that run the binary of the release of entry schema 6.
	schema6 map[string]bool
	// schema7 those that run the binary of the release of entry schema 7.
	schema7 map[string]bool
	// schema8 those that run the binary of the release of entry schema 8.
	schema8 map[string]bool
	// schema10 those that run the binary of the release of entry schema 10.
	schema10 map[string]bool
	// schema11 those that run the binary of the release of entry schema 11.
	schema11 map[string]bool
	// schema12 those that run the binary of the release of entry schema 12.
	schema12 map[string]bool
	// schema13 those that run the binary of the release of entry schema 13.
	schema13 map[string]bool
	// schema14 those that run the binary of the release of entry schema 14.
	schema14 map[string]bool
	// schema15 those that run the binary of the release of entry schema 15.
	schema15 map[string]bool
	// schema16 those that run the binary of the release of entry schema 16.
	schema16 map[string]bool
	// schema17 those that run the binary of the release of entry schema 17.
	schema17 map[string]bool
	// schema18 those that run the binary of the release of entry schema 18.
	schema18 map[string]bool
	// schema19 those that run the binary of the release of entry schema 19.
	schema19 map[string]bool
	// clock, when set, is the clock every node's leader stamps entries
	// with; nil is the system clock.
	clock ports.Clock
}

type recorder struct {
	mu     sync.Mutex
	events []ports.Event
}

func (r *recorder) Publish(_ context.Context, e ports.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return nil
}

func (r *recorder) all() []ports.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func newTestCluster(t *testing.T) *testCluster {
	t.Helper()
	return &testCluster{
		t: t, base: t.TempDir(), stores: map[string]*Store{}, members: map[string]Member{}, sockets: map[string]*heldSocket{},
		events: map[string]*recorder{}, down: map[string]bool{}, newer: map[string]bool{}, older: map[string]bool{}, schema3: map[string]bool{},
		schema4: map[string]bool{}, schema5: map[string]bool{}, schema6: map[string]bool{}, schema7: map[string]bool{}, schema8: map[string]bool{}, schema10: map[string]bool{},
		schema11: map[string]bool{}, schema12: map[string]bool{}, schema13: map[string]bool{}, schema14: map[string]bool{}, schema15: map[string]bool{}, schema16: map[string]bool{},
		schema17: map[string]bool{}, schema18: map[string]bool{}, schema19: map[string]bool{}, deaf: map[string]bool{},
	}
}

// leaderClient reaches the other stores of the test cluster on behalf of one.
type leaderClient struct {
	cluster *testCluster
	from    string
}

func (c leaderClient) target(id string) (*Store, error) {
	c.cluster.mu.Lock()
	defer c.cluster.mu.Unlock()
	store := c.cluster.stores[id]
	if store == nil || c.cluster.down[id] || c.cluster.down[c.from] {
		return nil, fmt.Errorf("%w: node %s cannot be reached", domain.ErrUnavailable, id)
	}
	return store, nil
}

func (c leaderClient) Propose(ctx context.Context, leaderID string, data []byte) ([]byte, error) {
	store, err := c.target(leaderID)
	if err != nil {
		return nil, err
	}
	result, err := store.ProposeLocal(ctx, data)
	c.cluster.mu.Lock()
	after := c.cluster.afterPropose
	c.cluster.mu.Unlock()
	if after != nil {
		err = after(err)
	}
	return result, err
}

func (c leaderClient) ReadIndex(ctx context.Context, leaderID string) (uint64, error) {
	store, err := c.target(leaderID)
	if err != nil {
		return 0, err
	}
	return store.ReadIndexLocal(ctx)
}

func (c leaderClient) Term(_ context.Context, nodeID string) (uint64, error) {
	store, err := c.target(nodeID)
	if err != nil {
		return 0, err
	}
	c.cluster.mu.Lock()
	deaf := c.cluster.deaf[nodeID]
	c.cluster.mu.Unlock()
	if deaf {
		return 0, fmt.Errorf("%w: node %s does not answer", domain.ErrUnavailable, nodeID)
	}
	return store.Term()
}

func clusterTiming() Timing {
	return Timing{
		// Short enough for quick elections, long enough that a busy
		// machine is not mistaken for a lost leader.
		Heartbeat: time.Second, Election: time.Second, LeaderLease: time.Second,
		Commit: 5 * time.Millisecond, LeaderWait: 8 * time.Second, TrailingLogs: 8,
	}
}

// start opens the store of a node, creating the node when it is new.
func (c *testCluster) start(id string, voter bool) *Store {
	c.t.Helper()
	c.mu.Lock()
	member, known := c.members[id]
	c.mu.Unlock()

	address := "127.0.0.1:0"
	if known {
		address = member.RaftAddr
	}
	listener := c.socket(id, address).open()
	if _, ok := c.events[id]; !ok {
		c.events[id] = &recorder{}
	}
	store, err := Open(c.t.Context(), Config{
		Dir: filepath.Join(c.base, id), Logger: slog.New(slog.DiscardHandler), Entropy: rand.Reader, Timing: clusterTiming(),
		NodeID: id, Events: c.events[id], Clock: c.clock,
		Cluster: &Cluster{
			Listener: listener, Advertise: listener.Addr().String(), Leader: leaderClient{cluster: c, from: id},
			Dial: func(ctx context.Context, address string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", address)
			},
		},
	})
	if err != nil {
		_ = listener.Close()
		c.t.Fatalf("Open %s: %v", id, err)
	}
	if c.newer[id] {
		asNextRelease(store)
	}
	if c.older[id] {
		asPreviousRelease(store)
	}
	if c.schema3[id] {
		asSchema3Release(store)
	}
	// The binary of schema 19 first, then 18, 17, 16, 15, 14, 13, 12, 11, 10,
	// 8, 7, 6, 5: a node of one that is taken back further runs the older
	// one.
	if c.schema19[id] {
		asSchema19Release(store)
	}
	if c.schema18[id] {
		asSchema18Release(store)
	}
	if c.schema17[id] {
		asSchema17Release(store)
	}
	if c.schema16[id] {
		asSchema16Release(store)
	}
	if c.schema15[id] {
		asSchema15Release(store)
	}
	if c.schema14[id] {
		asSchema14Release(store)
	}
	if c.schema13[id] {
		asSchema13Release(store)
	}
	if c.schema12[id] {
		asSchema12Release(store)
	}
	if c.schema11[id] {
		asSchema11Release(store)
	}
	if c.schema10[id] {
		asSchema10Release(store)
	}
	if c.schema8[id] {
		asSchema8Release(store)
	}
	if c.schema7[id] {
		asSchema7Release(store)
	}
	if c.schema6[id] {
		asSchema6Release(store)
	}
	if c.schema5[id] {
		asSchema5Release(store)
	}
	if c.schema4[id] {
		asSchema4Release(store)
	}
	c.mu.Lock()
	c.stores[id] = store
	c.members[id] = Member{ID: id, RaftAddr: listener.Addr().String(), Voter: voter}
	c.mu.Unlock()
	c.t.Cleanup(func() { _ = store.Close() })
	return store
}

// socket returns the socket that holds the Raft address of a node, binding
// it at address the first time the node starts.
func (c *testCluster) socket(id, address string) *heldSocket {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if socket, ok := c.sockets[id]; ok {
		return socket
	}
	listener, err := (&net.ListenConfig{}).Listen(c.t.Context(), "tcp", address)
	if err != nil {
		c.t.Fatalf("listen: %v", err)
	}
	socket := &heldSocket{listener: listener}
	go socket.serve()
	c.t.Cleanup(func() { _ = listener.Close() })
	c.sockets[id] = socket
	return socket
}

// heldSocket keeps the Raft address of a test node bound while the node is
// stopped, and hands what it accepts to the node only while it runs.
//
// The address must not be let go. The stores of every test in the package
// run in one process, talk over loopback and are named alike - m1, m2, m3,
// s4 - and Raft does not ask who answers at an address: an AppendEntries
// that succeeds counts towards the quorum whoever sent the success. A port
// a stopped node gave up could be bound by a node of another test running
// in parallel, which then answered for the stopped one: a leader without a
// quorum committed through it, the other test's node took entries of a log
// that was not its group's, and the stopped node could not get its address
// back to restart. A cluster does not depend on the address alone: nodetls
// dials an address of the form <node id>@<host:port> and accepts only the
// certificate of the cluster's CA that names that node. The plain TCP of
// this harness has no such check, so it keeps the address instead: while
// the node is stopped a connection to it is accepted and closed at once,
// which Raft takes as a node it cannot reach.
type heldSocket struct {
	listener net.Listener

	mu      sync.Mutex
	current *heldSession
}

// heldSession is one run of the node: the listener its store is given,
// closed when the store closes it.
type heldSession struct {
	socket *heldSocket
	conns  chan net.Conn
	done   chan struct{}
	once   sync.Once
}

// open starts a session for a node that starts.
func (h *heldSocket) open() *heldSession {
	session := &heldSession{socket: h, conns: make(chan net.Conn), done: make(chan struct{})}
	h.mu.Lock()
	h.current = session
	h.mu.Unlock()
	return session
}

// serve accepts until the socket is closed at the end of the test; any
// other failure to accept is waited out, so the address keeps answering.
func (h *heldSocket) serve() {
	for {
		conn, err := h.listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		h.mu.Lock()
		session := h.current
		h.mu.Unlock()
		if session == nil {
			_ = conn.Close()
			continue
		}
		select {
		case session.conns <- conn:
		case <-session.done:
			_ = conn.Close()
		}
	}
}

// Accept implements net.Listener.
func (s *heldSession) Accept() (net.Conn, error) {
	select {
	case conn := <-s.conns:
		return conn, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener: the node stops listening, the address
// stays bound.
func (s *heldSession) Close() error {
	s.once.Do(func() {
		close(s.done)
		s.socket.mu.Lock()
		if s.socket.current == s {
			s.socket.current = nil
		}
		s.socket.mu.Unlock()
	})
	return nil
}

// Addr implements net.Listener.
func (s *heldSession) Addr() net.Addr {
	return s.socket.listener.Addr()
}

// asNextRelease makes a store behave like the binary of a release that has
// a metadata version this binary does not have, in which creating a bucket
// is written differently.
func asNextRelease(s *Store) {
	const next = MetadataVersion + 1
	s.supported = next
	s.fsm.supported = next
	s.versionOf = func(e entry) byte {
		if e.Type == cmdCreateBucket {
			return next
		}
		return entrySchemaVersion
	}
}

// asPreviousRelease makes a store behave like the binary of the release
// before schema 3, which applies entry schema 2 and nothing newer: it
// announces 2 when it registers, writes nothing above it, and stops at an
// entry of schema 3.
func asPreviousRelease(s *Store) {
	s.supported = entrySchemaTimed
	s.fsm.supported = entrySchemaTimed
	s.versionOf = func(e entry) byte { return min(versionOf(e), entrySchemaTimed) }
}

// asSchema3Release makes a store behave like the binary of the release
// of schema 3, which applies entry schema 3 and nothing newer: it
// announces 3 when it registers, writes nothing above it - no bucket with its
// creator, and a put, a completion and a batch of reads as it always wrote
// them - and stops at an entry of schema 4.
func asSchema3Release(s *Store) {
	s.supported = entrySchema3
	s.fsm.supported = entrySchema3
	s.versionOf = func(e entry) byte { return min(versionOf(e), entrySchema3) }
}

// asSchema19Release makes a store behave like the binary of the release of
// schema 19 (0.23.0), which applies entry schema 19 and nothing newer: it
// announces 19, writes nothing above it - a change of the throttling
// settings is refused as unavailable - stops at an entry of schema 20 and
// does not open a state of schema 20. It is an imitation by its supported
// schema only: the real binary has no command of throttling at all, which
// is why an entry below 20 that carries one stops the state machine.
func asSchema19Release(s *Store) {
	s.supported = entrySchema19
	s.fsm.supported = entrySchema19
}

// asSchema18Release makes a store behave like the binary of the release of
// schema 18 (0.22.0), which applies entry schema 18 and nothing newer: it
// announces 18, writes nothing above it - every change of backups is
// refused as unavailable - stops at an entry of schema 19 and does not open
// a state of schema 19. It is an imitation by its supported schema only:
// the real binary has no command of backups at all, which is why an entry
// below 19 that carries one stops the state machine.
func asSchema18Release(s *Store) {
	s.supported = entrySchema18
	s.fsm.supported = entrySchema18
}

// asSchema17Release makes a store behave like the binary of the release of
// schema 17 (0.16.0 to 0.21.4), which applies entry schema 17 and nothing
// newer: it announces 17, writes nothing above it - a target that lists a
// sub-bucket is refused as unavailable, and an acknowledgement is made
// without its delivery report - stops at an entry of schema 18 and does not
// open a state of schema 18. It is an imitation by its supported schema
// only: the real binary refuses a slash in a target's list where it is
// applied (which this one does too, below 18) and has no field for the
// report at all, which is why an entry below 18 that carries one stops the
// state machine.
func asSchema17Release(s *Store) {
	s.supported = entrySchema17
	s.fsm.supported = entrySchema17
}

// asSchema16Release makes a store behave like the binary of the release of
// schema 16 (0.13.0 to 0.15.0), which applies entry schema 16 and nothing
// newer: it announces 16, writes nothing above it - a user with sharing
// limits of their own and the defaults of sharing are refused as
// unavailable - stops at an entry of schema 17 and does not open a state of
// schema 17. It is an imitation by its supported schema only, as
// asSchema15Release is: the real binary has no field for the limits at all,
// which is why an entry below 17 that carries them stops the state machine.
func asSchema16Release(s *Store) {
	s.supported = entrySchema16
	s.fsm.supported = entrySchema16
}

// asSchema15Release makes a store behave like the binary of schema 15
// (eab4be3, never released), which applies entry schema 15 and nothing
// newer: it announces 15, writes nothing above it - every command of files
// sent by email is refused as unavailable - stops at an entry of schema 16
// and does not open a state of schema 16. It is an imitation by its
// supported schema only, as asSchema14Release is: the real binary has no
// field for the commands at all.
func asSchema15Release(s *Store) {
	s.supported = entrySchema15
	s.fsm.supported = entrySchema15
}

// asSchema14Release makes a store behave like the binary of the release of
// schema 14 (0.12.0, build 456), which applies entry schema 14 and nothing
// newer: it announces 14, writes nothing above it - a transformations
// document of version 4, a claim and a sweep of numbers are refused as
// unavailable - stops at an entry of schema 15 and does not open a state of
// schema 15. It is an imitation by its supported schema only, as
// asSchema13Release is: the real release does not read a document of
// version 4 at all, which is why checkTransformations refuses it below 15.
func asSchema14Release(s *Store) {
	s.supported = entrySchema14
	s.fsm.supported = entrySchema14
}

// asSchema13Release makes a store behave like the binary of the release of
// schema 13 (0.11.0, build 451), which applies entry schema 13 and nothing
// newer: it announces 13, writes nothing above it - settings without a limit
// of depth are refused as unavailable, a sub-bucket deeper than 15 levels as
// too deep, and a sign-in is proposed without its time - stops at an entry
// of schema 14 and does not open a state of schema 14. It is an imitation by
// its supported schema only, as asSchema12Release is: the real release has
// no field for the time of a sign-in and would drop it from an entry that
// claimed schema 13, which is why no binary writes one (decodeEntry refuses
// it).
func asSchema13Release(s *Store) {
	s.supported = entrySchema13
	s.fsm.supported = entrySchema13
}

// asSchema12Release makes a store behave like the binary of the release of
// schema 12 (0.10.0, build 429; 0.10.1, build 432), which applies entry
// schema 12 and nothing newer: it announces 12, writes nothing above it -
// the settings of uploads and a user with an upload limit are refused as
// unavailable when they are proposed - stops at an entry of schema 13 and
// does not open a state of schema 13. It is an imitation by its supported
// schema only, as asSchema11Release is: the real release has no field for a
// user's limit and would drop it from an entry that claimed schema 12,
// which is why no binary writes one (decodeEntry refuses it).
func asSchema12Release(s *Store) {
	s.supported = entrySchema12
	s.fsm.supported = entrySchema12
}

// asSchema11Release makes a store behave like the binary of the release of
// schema 11 (0.9.0, build 414), which applies entry schema 11 and nothing
// newer: it announces 11, writes nothing above it - a path, the settings of
// sub-buckets and a document of version 2 are refused as unavailable when
// they are proposed - stops at an entry of schema 12 and does not open a
// state of schema 12. In an entry of schema 11 it refuses a path and a
// document of version 2 where they are applied, as this binary does.
//
// It is an imitation by its supported schema only; versionOf is not pinned.
// Proposed through it, a path is refused with domain.ErrUnavailable by the
// level check of this binary, where the real 0.9.0 refuses it with
// domain.ErrInvalidArgument before proposing (ValidateSubBucketName). Either
// way nothing is proposed and no replica diverges; what the real binary
// answers is proven by the rolling upgrade from the build of 9db867e (PLAN
// AK.8, TestRollingUpgradeFromSchema11ToSchema12).
func asSchema11Release(s *Store) {
	s.supported = entrySchema11
	s.fsm.supported = entrySchema11
}

// asSchema10Release makes a store behave like the binary of the release of
// schema 10 (build 409), which applies entry schema 10 and nothing newer.
func asSchema10Release(s *Store) {
	s.supported = entrySchema10
	s.fsm.supported = entrySchema10
}

// asSchema5Release makes a store behave like the binary of the release
// before this one, which applies entry schema 5 and nothing newer: it
// announces 5 when it registers, writes nothing above it, and stops at an
// entry of schema 6. Revoking a node, which only this release can be asked,
// that binary has no caller for; asked of this stand-in it is answered as
// this release answers it below level 6: unavailable, with nothing logged.
// asSchema6Release makes a store behave like the binary of the release of
// schema 6, which applies entry schema 6 and nothing newer.
// asSchema8Release makes a store behave like the binary of the release of
// schema 8 (build 403), which applies entry schema 8 and nothing newer.
func asSchema8Release(s *Store) {
	s.supported = entrySchema8
	s.fsm.supported = entrySchema8
}

func asSchema7Release(s *Store) {
	s.supported = entrySchema7
	s.fsm.supported = entrySchema7
}

func asSchema6Release(s *Store) {
	s.supported = entrySchema6
	s.fsm.supported = entrySchema6
}

func asSchema5Release(s *Store) {
	s.supported = entrySchema5
	s.fsm.supported = entrySchema5
}

// asSchema4Release makes a store behave like the binary of the release
// of schema 4, which applies entry schema 4 and nothing newer: it
// announces 4 when it registers, writes nothing above it - a bucket as it
// always wrote one, a delete without who deleted - and stops at an entry of
// schema 5. What only this release can be asked - a quota, a walk, a target,
// a replica - that binary has no caller for; asked of this stand-in it is
// answered as this release answers it below level 5: unavailable, with
// nothing logged.
func asSchema4Release(s *Store) {
	s.supported = entrySchema4
	s.fsm.supported = entrySchema4
}

// allOfSchema4 makes every node named run the release of schema 4 when it
// is started.
func (c *testCluster) allOfSchema4(ids ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		c.schema4[id] = true
	}
}

func (c *testCluster) stop(id string) {
	c.t.Helper()
	c.mu.Lock()
	store := c.stores[id]
	delete(c.stores, id)
	c.mu.Unlock()
	if err := store.Close(); err != nil {
		c.t.Fatalf("Close %s: %v", id, err)
	}
}

// form starts voters and others and forms the group from them.
func (c *testCluster) form(voters, others []string) {
	c.t.Helper()
	for _, id := range voters {
		c.start(id, true)
	}
	for _, id := range others {
		c.start(id, false)
	}
	var members []Member
	for _, id := range slices.Concat(voters, others) {
		members = append(members, c.members[id])
	}
	// Every voter bootstraps with the same list; the others wait to hear
	// from the leader.
	for _, id := range voters {
		if err := c.stores[id].Bootstrap(members); err != nil {
			c.t.Fatalf("Bootstrap %s: %v", id, err)
		}
	}
	c.ready(slices.Concat(voters, others)...)
}

// ready waits for each node to be ready. A node that was stopped and
// started again is reached only when the leader next tries it, and Raft
// backs off from a peer it failed to reach - up to 10 s between tries -
// so a node that comes back can wait that long twice before it hears from
// the leader, and longer than 30 s in all on a busy Windows runner.
func (c *testCluster) ready(ids ...string) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), time.Minute)
	defer cancel()
	for _, id := range ids {
		if err := c.store(id).WaitReady(ctx); err != nil {
			c.t.Fatalf("node %s did not become ready: %v", id, err)
		}
	}
}

func (c *testCluster) store(id string) *Store {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stores[id]
}

// leader waits for a leader among the running stores and returns its ID.
func (c *testCluster) leader() string {
	c.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for id, store := range c.stores {
			if store.IsLeader() {
				c.mu.Unlock()
				return id
			}
		}
		c.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatal("no leader was elected")
	return ""
}

func (c *testCluster) register(ids ...string) {
	c.t.Helper()
	for _, id := range ids {
		store := c.store(id)
		node := cluster.Node{
			ID: id, RPCAddr: id + ":9002", RaftAddr: c.members[id].RaftAddr, Roles: cluster.AllRoles(),
			MetadataVersion: int(store.supported),
		}
		// A node registers until it is heard, as cactusfs does when it
		// starts: a leader can be lost while the entry is committed on a
		// busy runner, and setting the same node again changes nothing.
		deadline := time.Now().Add(20 * time.Second)
		for {
			err := store.SetNode(c.t.Context(), node)
			if err == nil {
				break
			}
			transient := errors.Is(err, domain.ErrNotLeader) || errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown)
			if !transient || time.Now().After(deadline) {
				c.t.Fatalf("SetNode %s: %v", id, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestEveryNodeOfAClusterHonoursTheContract: the whole metadata contract,
// asked of a node that neither leads nor votes. Every change it makes is
// forwarded to the leader and every read waits for the leader's index, so it
// must behave exactly like a store on its own.
func TestEveryNodeOfAClusterHonoursTheContract(t *testing.T) {
	t.Parallel()
	porttest.MetadataContract(t, func(t *testing.T) porttest.Metadata {
		c := newTestCluster(t)
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		// Every member says which schema it applies, as nodes do when
		// they start: without that the cluster stays at the first.
		c.register("m1", "m2", "m3", "s4")
		// The node that is asked has to have seen the registrations
		// itself before it will write what needs the newer schema.
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == MetadataVersion
		})
		return c.store("s4")
	})
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema3: what schema 3 added,
// asked of a node that neither leads nor votes, in a cluster whose members
// have all said that they apply it.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema3(t *testing.T) {
	t.Parallel()
	porttest.Schema3Contract(t, func(t *testing.T) porttest.Schema3 {
		c := newTestCluster(t)
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		// The contract has two gateways hand in what they counted. A
		// cluster takes that from nodes it knows, so they are made known:
		// nodes that are no members of the metadata group, as gateways
		// without the meta role are none.
		for _, id := range []string{"node-a", "node-b"} {
			node := cluster.Node{ID: id, RPCAddr: id + ":9002", Roles: cluster.Roles{cluster.RoleGateway}, MetadataVersion: MetadataVersion}
			if err := c.store("s4").SetNode(t.Context(), node); err != nil {
				t.Fatalf("SetNode %s: %v", id, err)
			}
		}
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == MetadataVersion
		})
		return c.store("s4")
	})
}

// TestEveryNodeOfAClusterHonoursTheContractOfSchema4: what schema 4 added -
// who created a bucket, and the latest uploads and downloads of every bucket
// - asked of a node that neither leads nor votes, in a cluster whose members
// have all said that they apply it.
func TestEveryNodeOfAClusterHonoursTheContractOfSchema4(t *testing.T) {
	t.Parallel()
	porttest.Schema4Contract(t, func(t *testing.T) porttest.Schema4 {
		c := newTestCluster(t)
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		c.register("m1", "m2", "m3", "s4")
		// The gateways that hand in what they counted, made known to the
		// cluster as the contract of schema 3 makes them known.
		for _, id := range []string{"node-a", "node-b"} {
			node := cluster.Node{ID: id, RPCAddr: id + ":9002", Roles: cluster.Roles{cluster.RoleGateway}, MetadataVersion: MetadataVersion}
			if err := c.store("s4").SetNode(t.Context(), node); err != nil {
				t.Fatalf("SetNode %s: %v", id, err)
			}
		}
		eventually(t, "the node to see every member's version", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == MetadataVersion
		})
		return c.store("s4")
	})
}

// TestReadAfterWriteOnEveryNode: a change acknowledged on one node is seen by
// the very next read on any other, voter or not.
func TestReadAfterWriteOnEveryNode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	c.form(nodes[:3], nodes[3:])

	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "bkt"}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	for i := range 60 {
		writer, reader := nodes[i%4], nodes[(i+1+i/4)%4]
		version := porttest.SampleVersion("bkt", fmt.Sprintf("k%d", i%3), byte(i))
		if _, err := c.store(writer).PutVersion(ctx, version); err != nil {
			t.Fatalf("PutVersion on %s: %v", writer, err)
		}
		got, err := c.store(reader).GetObject(ctx, "bkt", version.Key)
		if err != nil || got.VersionID != version.VersionID {
			t.Fatalf("write %d on %s, then read on %s: version %s, %v; want %s", i, writer, reader, got.VersionID, err, version.VersionID)
		}
		if referenced, err := c.store(reader).IsDataReferenced(ctx, version.DataID); err != nil || !referenced {
			t.Fatalf("write %d on %s: its data is not referenced on %s (%v)", i, writer, reader, err)
		}
	}

	// What the state machine answers travels back with the forwarded call:
	// the version an overwrite replaced, and a refusal as the same error.
	first := porttest.SampleVersion("bkt", "answer", 1)
	if _, err := c.store("s4").PutVersion(ctx, first); err != nil {
		t.Fatal(err)
	}
	replaced, err := c.store("s4").PutVersion(ctx, porttest.SampleVersion("bkt", "answer", 2))
	if err != nil || replaced.Removed == nil || replaced.Removed.DataID != first.DataID {
		t.Errorf("forwarded overwrite: replaced = %+v, %v; want the first version", replaced, err)
	}
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "bkt"}); !errors.Is(err, domain.ErrBucketAlreadyExists) ||
		errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Errorf("forwarded refusal = %v, want %v and a definite outcome", err, domain.ErrBucketAlreadyExists)
	}
}

// TestLeaderChange: the leader dies. The others elect a new one and go on;
// nothing acknowledged is lost; the old leader comes back as a follower and
// catches up.
func TestLeaderChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "bkt"}); err != nil {
		t.Fatal(err)
	}
	acknowledged := map[string]string{}
	var written byte
	tryPut := func(node string, i int) error {
		written++
		version := porttest.SampleVersion("bkt", fmt.Sprintf("k%03d", i), written)
		if _, err := c.store(node).PutVersion(ctx, version); err != nil {
			return fmt.Errorf("PutVersion %d on %s: %w", i, node, err)
		}
		acknowledged[version.Key] = version.VersionID.String()
		return nil
	}
	put := func(node string, i int) {
		t.Helper()
		if err := tryPut(node, i); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		put("s4", i)
	}

	fallbacks := 0
	for round := range 3 {
		old := c.leader()
		c.stop(old)
		// The very next write, on a node that just lost its leader, waits
		// for the election instead of failing: it is answered once a
		// leader is elected. Only when no leader is elected within the
		// store's whole leader wait - as on a busy Windows runner, where
		// the two voters left can split their votes more than once (PLAN
		// BJ.8) - may it fail, as unavailable and certain to have changed
		// nothing, and not before it has waited all of it; it is then
		// made again once the test cluster has a leader. That is allowed
		// in one round of the three at most, and never when s4 had named
		// one leader, unchanged, for followerGrace before the write failed
		// and that leader still leads, in the same term, when it fails: a
		// store that knew a leader that long and still failed has stopped
		// following the leader it was told of.
		first := 100 * (round + 1)
		s4 := c.store("s4")
		watch := watchLeaderOf(c, s4, old)
		begun := time.Now()
		err := tryPut("s4", first)
		seen := watch()
		if err != nil {
			took, wait := time.Since(begun), s4.leaderWait
			t.Logf("round %d: the first write after %s stopped failed after %s (s4 named the leader %q for %s; it still leads in that term: %t): %v",
				round, old, took, seen.ID, seen.For, seen.StillLeads, err)
			if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
				t.Fatalf("round %d: the first write after the leader stopped: %v; want it answered, or unavailable after the leader wait", round, err)
			}
			if took < wait {
				t.Fatalf("round %d: the first write after the leader stopped failed after %s, before the leader wait of %s: %v", round, took, wait, err)
			}
			if seen.ID != "" && seen.StillLeads && seen.For >= followerGrace(s4) {
				t.Fatalf("round %d: s4 named the leader %s for %s, which still leads in that term, and failed the write: %v",
					round, seen.ID, seen.For, err)
			}
			if fallbacks++; fallbacks > 1 {
				t.Fatalf("round %d: the first write after the leader stopped failed in %d rounds; one at most may meet a slow election", round, fallbacks)
			}
			c.leader()
			put("s4", first)
		}
		for i := 1; i < 10; i++ {
			put("s4", first+i)
		}
		if now := c.leader(); now == old {
			t.Fatalf("round %d: the stopped node %s still leads", round, old)
		}
		c.start(old, true)
		c.ready(old)
		for key, want := range acknowledged {
			got, err := c.store(old).GetObject(ctx, "bkt", key)
			if err != nil || got.VersionID.String() != want {
				t.Fatalf("round %d: %s on the returned node: %s, %v; want %s", round, key, got.VersionID, err, want)
			}
		}
	}
}

// followerGrace is how long a store may know a leader and still fail to
// reach it, in the timing of the test cluster: a leader that stepped down
// can be named for its lease and two heartbeats more, and one forwarded
// attempt can take a round of confirmations (confirmWait); onLeader looks
// for the leader at least every 100 ms, and half a second is a margin.
func followerGrace(s *Store) time.Duration {
	timing := clusterTiming()
	return timing.LeaderLease + 2*timing.Heartbeat + s.confirmWait + 500*time.Millisecond
}

// leaderSeen is what watchLeaderOf found when it was stopped.
type leaderSeen struct {
	// ID is the leader s named at the end, other than the stopped node and
	// s itself; "" for none.
	ID string
	// For is how long s had named it without a change, at the end.
	For time.Duration
	// StillLeads: the store named still led at the end, in the term it was
	// in when s first named it.
	StillLeads bool
}

// watchLeaderOf watches the leader store s names until the returned
// function is called, which says what it found then.
func watchLeaderOf(c *testCluster, s *Store, stopped string) func() leaderSeen {
	var (
		mu    sync.Mutex
		id    string
		since time.Time
		term  uint64
	)
	termOf := func(node string) (uint64, bool) {
		store := c.store(node)
		if store == nil {
			return 0, false
		}
		t, err := store.Term()
		return t, err == nil
	}
	look := func() {
		_, seen := s.raft.LeaderWithID()
		now := string(seen)
		if now == stopped || now == s.nodeID {
			now = ""
		}
		mu.Lock()
		defer mu.Unlock()
		if now != id {
			id, since, term = now, time.Now(), 0
			if now != "" {
				term, _ = termOf(now)
			}
		}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			look()
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() leaderSeen {
		close(done)
		<-finished
		look()
		mu.Lock()
		defer mu.Unlock()
		seen := leaderSeen{ID: id}
		if id == "" {
			return seen
		}
		seen.For = time.Since(since)
		store := c.store(id)
		now, ok := termOf(id)
		seen.StillLeads = store != nil && store.IsLeader() && ok && term != 0 && now == term
		return seen
	}
}

// TestNoQuorumNoAnswer: without a majority of voters nothing can be written,
// and nothing is read either - a read could be stale, and a stale read
// breaks read-after-write. Requests fail as unavailable, in bounded time,
// and work again when the quorum is back.
func TestNoQuorumNoAnswer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "bkt"}); err != nil {
		t.Fatal(err)
	}

	c.stop("m2")
	c.stop("m3")
	for _, id := range []string{"m1", "s4"} {
		begun := time.Now()
		if _, err := c.store(id).GetBucket(ctx, "bkt"); !errors.Is(err, domain.ErrUnavailable) {
			t.Errorf("read on %s without a quorum = %v, want %v", id, err, domain.ErrUnavailable)
		}
		err := c.store(id).CreateBucket(ctx, bucket.Bucket{Name: "other"})
		if !errors.Is(err, domain.ErrUnavailable) && !errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("write on %s without a quorum = %v, want it to fail as unavailable or unknown", id, err)
		}
		if took := time.Since(begun); took > 20*time.Second {
			t.Errorf("requests on %s without a quorum took %s", id, took)
		}
		if err := c.store(id).Check(ctx); err == nil && id == "s4" {
			// s4 may still believe in the old leader for a moment; what
			// matters is that it answers nothing.
			continue
		}
	}
	// The local view keeps answering: it is for finding drives and nodes
	// while the group has no leader.
	if _, err := c.store("s4").Local().Nodes(ctx); err != nil {
		t.Errorf("local view without a quorum: %v", err)
	}

	c.start("m2", true)
	c.ready("m1", "m2", "s4")
	if _, err := c.store("s4").GetBucket(ctx, "bkt"); err != nil {
		t.Errorf("read after the quorum returned: %v", err)
	}
}

// TestAStoppedTestNodeKeepsItsAddress: the harness holds the address of a
// stopped node, so that no node of another test can bind it and answer Raft
// in its place, and gives it back to the node when it starts again.
func TestAStoppedTestNodeKeepsItsAddress(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, nil)
	c.stop("m2")
	c.stop("m3")
	for _, id := range []string{"m2", "m3"} {
		if listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.members[id].RaftAddr); err == nil {
			_ = listener.Close()
			t.Errorf("the address of the stopped node %s could be bound by another", id)
		}
	}
	if err := c.store("m1").CreateBucket(ctx, bucket.Bucket{Name: "other"}); !errors.Is(err, domain.ErrUnavailable) &&
		!errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Errorf("write on m1 with both other voters stopped = %v, want it to fail as unavailable or unknown", err)
	}
	c.start("m2", true)
	c.start("m3", true)
	c.ready("m1", "m2", "m3")
	if err := c.store("m3").CreateBucket(ctx, bucket.Bucket{Name: "after"}); err != nil {
		t.Errorf("write after the nodes restarted at their addresses: %v", err)
	}
}

// TestJoinAndLeave: nodes are added to a running group, with and without a
// vote, and removed again.
func TestJoinAndLeave(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, nil)
	if err := c.store("m1").CreateBucket(ctx, bucket.Bucket{Name: "before"}); err != nil {
		t.Fatal(err)
	}

	// A node that is not the leader cannot change the membership.
	follower := "m1"
	if c.leader() == "m1" {
		follower = "m2"
	}
	if err := c.store(follower).AddMember(ctx, Member{ID: "x", RaftAddr: "127.0.0.1:1"}); !errors.Is(err, domain.ErrNotLeader) {
		t.Errorf("AddMember on a follower = %v, want %v", err, domain.ErrNotLeader)
	}
	if err := c.store(follower).RemoveMember(ctx, "m3"); !errors.Is(err, domain.ErrNotLeader) {
		t.Errorf("RemoveMember on a follower = %v, want %v", err, domain.ErrNotLeader)
	}
	if err := c.store(c.leader()).AddMember(ctx, Member{ID: "Not A Name", RaftAddr: "127.0.0.1:1"}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("AddMember with a bad ID = %v, want %v", err, domain.ErrInvalidArgument)
	}

	// A new node knows of no group until the leader adds it.
	gateway := c.start("g4", false)
	if formed, err := gateway.Formed(); err != nil || formed {
		t.Fatalf("Formed on a new node = %v, %v; want false", formed, err)
	}
	if err := c.store(c.leader()).AddMember(ctx, c.members["g4"]); err != nil {
		t.Fatalf("AddMember g4: %v", err)
	}
	c.ready("g4")
	if formed, err := gateway.Formed(); err != nil || !formed {
		t.Errorf("Formed after joining = %v, %v; want true", formed, err)
	}
	if _, err := gateway.GetBucket(ctx, "before"); err != nil {
		t.Errorf("the joined node does not have the state from before it joined: %v", err)
	}
	if err := gateway.CreateBucket(ctx, bucket.Bucket{Name: "from-g4"}); err != nil {
		t.Errorf("write through the joined node: %v", err)
	}

	// Two more voters make five; then two voters can be lost.
	for _, id := range []string{"m5", "m6"} {
		c.start(id, true)
		if err := c.store(c.leader()).AddMember(ctx, c.members[id]); err != nil {
			t.Fatalf("AddMember %s: %v", id, err)
		}
		c.ready(id)
	}
	members, err := c.store("g4").Members()
	voters := 0
	for _, m := range members {
		if m.Voter {
			voters++
		}
	}
	if err != nil || len(members) != 6 || voters != 5 {
		t.Fatalf("Members = %+v, %v; want six with five voters", members, err)
	}
	c.stop("m1")
	c.stop("m2")
	// The three voters left elect a leader among them - one of the two
	// stopped may have led - before the write: a write while there is none
	// is answered as unavailable, which is the store's answer, not this
	// test's question.
	c.leader()
	if err := c.store("g4").CreateBucket(ctx, bucket.Bucket{Name: "with-three-of-five"}); err != nil {
		t.Fatalf("write with three of five voters: %v", err)
	}

	// The two dead voters are removed; the group is three again and can
	// lose one more.
	for _, id := range []string{"m1", "m2"} {
		if err := c.store(c.leader()).RemoveMember(ctx, id); err != nil {
			t.Fatalf("RemoveMember %s: %v", id, err)
		}
	}
	eventually(t, "the membership to shrink", func() bool {
		members, err := c.store("g4").Members()
		return err == nil && len(members) == 4
	})
	c.stop("m3")
	c.leader()
	if err := c.store("g4").CreateBucket(ctx, bucket.Bucket{Name: "with-two-of-three"}); err != nil {
		t.Fatalf("write after the removal, with two of three voters: %v", err)
	}
}

// TestUnreachableLeader: what a node may conclude when its call to the leader
// fails. If the entry certainly was not logged, the node tries again and the
// caller never notices. If it may have been, the caller must be told so - it
// decides whether shards are kept.
func TestUnreachableLeader(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})

	// The answer is lost after the leader committed the entry. (Only then:
	// a leader that answered that it did not take the entry - on a busy
	// machine it may have lost its place a moment before - logged nothing,
	// says so, and is asked again; were that answer lost too, the entry
	// would be called "perhaps committed" and looked for in vain.)
	lost := errors.New("connection reset")
	c.mu.Lock()
	c.afterPropose = func(err error) error {
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, lost)
	}
	c.mu.Unlock()
	err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "maybe"})
	if !errors.Is(err, domain.ErrOutcomeUnknown) || !errors.Is(err, lost) {
		t.Fatalf("CreateBucket whose answer was lost = %v, want %v", err, domain.ErrOutcomeUnknown)
	}
	c.mu.Lock()
	c.afterPropose = nil
	c.mu.Unlock()
	if _, err := c.store("s4").GetBucket(ctx, "maybe"); err != nil {
		t.Errorf("the entry of unknown outcome did take effect, and must be visible: %v", err)
	}

	// The leader cannot be reached at all; it comes back before the wait is
	// over. Nothing was sent, so the node simply tries again.
	leader := c.leader()
	c.mu.Lock()
	c.down[leader] = true
	c.mu.Unlock()
	go func() {
		time.Sleep(300 * time.Millisecond)
		c.mu.Lock()
		delete(c.down, leader)
		c.mu.Unlock()
	}()
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "patient"}); err != nil {
		t.Errorf("CreateBucket while the leader was briefly unreachable = %v, want success", err)
	}

	// It stays unreachable: the request fails as unavailable, definitely.
	c.mu.Lock()
	c.down["s4"] = true
	c.mu.Unlock()
	err = c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "never"})
	if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Errorf("CreateBucket with the leader unreachable = %v, want a definite %v", err, domain.ErrUnavailable)
	}
	if _, err := c.store("s4").GetBucket(ctx, "patient"); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("read with the leader unreachable = %v, want %v", err, domain.ErrUnavailable)
	}
	c.mu.Lock()
	delete(c.down, "s4")
	c.mu.Unlock()
	if _, err := c.store("s4").GetBucket(ctx, "never"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Errorf("the bucket of the failed request: %v, want %v", err, domain.ErrBucketNotFound)
	}
}

// TestRollingUpgrade: binaries of release N and N+1 run side by side while a
// cluster is upgraded node by node. Release N+1 writes one command in a new
// way that release N cannot apply. No node may log such an entry while any
// member is still on N - its state machine would stop - and every node may
// once all are on N+1.
func TestRollingUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "from-release-n"}); err != nil {
		t.Fatal(err)
	}

	for i, id := range nodes {
		// The node is stopped and comes back with the new binary.
		c.stop(id)
		c.mu.Lock()
		c.newer[id] = true
		c.mu.Unlock()
		c.start(id, id != "s4")
		c.ready(id)

		// Before it has registered its new version, and while older nodes
		// remain, it must not use the new format - whether it leads or
		// forwards to a leader of either release.
		name := fmt.Sprintf("during-upgrade-%d", i)
		err := c.store(id).CreateBucket(ctx, bucket.Bucket{Name: name})
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Fatalf("node %s on N+1, with members on N: CreateBucket = %v, want a definite %v", id, err, domain.ErrUnavailable)
		}
		c.register(id)
		// Everything that both releases understand keeps working, on every
		// node, throughout.
		for _, other := range nodes {
			version := porttest.SampleVersion("from-release-n", "k-"+other, byte(i))
			if _, err := c.store(other).PutVersion(ctx, version); err != nil {
				t.Fatalf("upgrade step %d: PutVersion on %s: %v", i, other, err)
			}
			if err := c.store(other).Check(ctx); err != nil {
				t.Fatalf("upgrade step %d: node %s is not healthy: %v", i, other, err)
			}
		}
		if i < len(nodes)-1 {
			if err := c.store(id).CreateBucket(ctx, bucket.Bucket{Name: name}); !errors.Is(err, domain.ErrUnavailable) {
				t.Fatalf("node %s registered, older members remain: CreateBucket = %v, want %v", id, err, domain.ErrUnavailable)
			}
		}
	}

	// All four are on N+1: the new format is in use, everywhere.
	for i, id := range nodes {
		name := fmt.Sprintf("after-upgrade-%d", i)
		if err := c.store(id).CreateBucket(ctx, bucket.Bucket{Name: name}); err != nil {
			t.Fatalf("after the upgrade: CreateBucket on %s: %v", id, err)
		}
		for _, other := range nodes {
			if _, err := c.store(other).GetBucket(ctx, name); err != nil {
				t.Errorf("after the upgrade: bucket of %s on %s: %v", id, other, err)
			}
		}
	}

	// A leader refuses an entry newer than the cluster's level even when a
	// node that miscounted sends it one.
	if err := c.store("s4").RemoveNode(ctx, "m2"); err != nil {
		t.Fatal(err)
	}
	data, err := encodeEntry(entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "smuggled"}}, MetadataVersion+1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.store(c.leader()).ProposeLocal(ctx, data); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Errorf("ProposeLocal of an entry above the cluster's level = %v, want %v", err, domain.ErrUnsupportedFormat)
	}
	if _, err := c.store("s4").GetBucket(ctx, "smuggled"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Errorf("the refused entry took effect: %v", err)
	}
}

// TestAnOlderNodeStopsRatherThanMisapply: if an entry of a newer format does
// reach a node that cannot apply it, that node's state machine stops and the
// node leaves the group; it never guesses. The rest of the cluster goes on.
// That is so for a release to come, for this release and the one before it -
// a node of schema 4 that meets an entry of schema 5 - and for the releases
// before: a node of schema 2 that meets an entry of schema 3.
func TestAnOlderNodeStopsRatherThanMisapply(t *testing.T) {
	t.Parallel()
	definition := tagging.Definition{Key: "too-new", CreatedAt: time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)}
	tests := map[string]struct {
		// prepare says which binaries run where, before the nodes start.
		prepare func(c *testCluster)
		// claimed is the version the old node s4 is wrongly said to have.
		claimed int
		// claimedState is the same version as a state says its schema.
		claimedState uint64
		// write makes the entry s4 cannot apply; wrote asks for what it
		// made.
		write func(ctx context.Context, s *Store) error
		wrote func(ctx context.Context, s *Store) error
	}{
		"a release to come": {
			prepare:      func(c *testCluster) { c.newer["m1"], c.newer["m2"], c.newer["m3"] = true, true, true },
			claimed:      MetadataVersion + 1,
			claimedState: uint64(MetadataVersion + 1),
			write: func(ctx context.Context, s *Store) error {
				return s.CreateBucket(ctx, bucket.Bucket{Name: "too-new"})
			},
			wrote: func(ctx context.Context, s *Store) error {
				_, err := s.GetBucket(ctx, "too-new")
				return err
			},
		},
		"schema 5 and the release before": {
			prepare:      func(c *testCluster) { c.schema4["s4"] = true },
			claimed:      entrySchema5,
			claimedState: uint64(entrySchema5),
			write: func(ctx context.Context, s *Store) error {
				return s.PutTarget(ctx, porttest.SampleTarget("too-new", delivery.KindWebhook), audit.Record{})
			},
			wrote: func(ctx context.Context, s *Store) error {
				_, err := s.GetTarget(ctx, "too-new")
				return err
			},
		},
		"schema 3 and the release before": {
			prepare:      func(c *testCluster) { c.older["s4"] = true },
			claimed:      entrySchema3,
			claimedState: uint64(entrySchema3),
			write: func(ctx context.Context, s *Store) error {
				return s.PutTagDefinition(ctx, definition, audit.Record{})
			},
			wrote: func(ctx context.Context, s *Store) error {
				_, err := s.GetTagDefinition(ctx, "too-new")
				return err
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c := newTestCluster(t)
			test.prepare(c)
			c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
			// Only the newer nodes are registered; the old node s4 is a
			// member the others do not know the version of, and so the
			// cluster stays below their level until s4 is counted.
			c.register("m1", "m2", "m3")
			if err := test.write(ctx, c.store("m1")); !errors.Is(err, domain.ErrUnavailable) {
				t.Fatalf("the write with an unregistered member = %v, want %v", err, domain.ErrUnavailable)
			}

			// Force the situation the rules exist to prevent: s4 claims
			// a version it does not have.
			lying := cluster.Node{ID: "s4", RPCAddr: "s4:9002", Roles: cluster.AllRoles(), MetadataVersion: test.claimed}
			if err := c.store("m1").SetNode(ctx, lying); err != nil {
				t.Fatal(err)
			}
			// m1 may need a moment to see the registration it just made.
			eventually(t, "the new format to be used", func() bool {
				return test.write(ctx, c.store("m1")) == nil
			})
			eventually(t, "the old node to stop", func() bool {
				return errors.Is(c.store("s4").Check(ctx), domain.ErrUnsupportedFormat)
			})
			// Requests are refused as unavailable, saying why.
			if _, err := c.store("s4").GetBucket(ctx, "too-new"); !refusedAsStopped(err, domain.ErrUnsupportedFormat) {
				t.Errorf("read on the stopped node = %v, want %v saying %v", err, domain.ErrUnavailable, domain.ErrUnsupportedFormat)
			}
			if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "x"}); !refusedAsStopped(err, domain.ErrUnsupportedFormat) {
				t.Errorf("write on the stopped node = %v, want %v saying %v", err, domain.ErrUnavailable, domain.ErrUnsupportedFormat)
			}
			// It did not apply the entry in some other way: nothing of
			// schema 3 is in its state, and nothing of schema 5, and the
			// state still says what it said.
			if got := rawState(t, c.store("s4").fsm, slices.Concat(schema3Buckets(), schema5Buckets())...); len(got) != 0 {
				t.Errorf("the stopped node holds %v", got)
			}
			if schema := stateSchema(t, c.store("s4").fsm); schema >= test.claimedState {
				t.Errorf("the stopped node's state says schema %d", schema)
			}
			for _, id := range []string{"m1", "m2", "m3"} {
				if err := test.wrote(ctx, c.store(id)); err != nil {
					t.Errorf("node %s: %v", id, err)
				}
			}
		})
	}
}

// TestRollingUpgradeToSchema3: a cluster of the release before this one -
// entry schema 2 - is upgraded node by node. While any member is of that
// release nothing of schema 3 is logged: what needs it is refused as
// unavailable, definitely and before anything is written, and a put or a
// completion goes without who made the version and succeeds. Nothing that
// worked before is refused, on any node, at any step. The state stays what
// the release before wrote until schema 3 is first used; then every node
// holds the same.
//
// The release the nodes come back with is the one of schema 3: with this
// one, of schema 4, the first put after the last registration would be an
// entry of schema 4, and the state would say 4 before schema 3 was looked at.
// That upgrade is TestRollingUpgradeToSchema4.
func TestRollingUpgradeToSchema3(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	for _, id := range nodes {
		c.older[id] = true
	}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	created := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 2", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchemaTimed
		})
	}
	// The release before at work: what schema 2 has.
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "b", CreatedAt: created}); err != nil {
		t.Fatal(err)
	}
	if err := c.store("m1").SetBucketConfig(ctx, "b", bucket.ConfigPolicy, []byte(`{"from":"schema 2"}`)); err != nil {
		t.Fatal(err)
	}
	read, err := c.store("m2").PutVersion(ctx, porttest.SampleVersion("b", "reports/read", 1))
	if err != nil {
		t.Fatal(err)
	}
	rules, err := bucket.TagRules{Lowercase: true, Required: []bucket.RequiredTag{{Key: "stage"}}}.Document()
	if err != nil {
		t.Fatal(err)
	}

	// small is a small number as a byte, without a conversion that could
	// lose something: the serial numbers below are fill bytes too.
	small := func(n int) uint8 {
		return [...]uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40, 41, 42, 43, 44, 45, 46, 47, 48, 49, 50, 51, 52, 53, 54, 55, 56, 57, 58, 59, 60, 61, 62, 63}[n]
	}
	// needsSchema3 is one of everything that cannot be written below
	// schema 3. serial keeps what one call makes apart from the next.
	needsSchema3 := func(s *Store, serial uint8) map[string]func() error {
		name := fmt.Sprintf("s%d", serial)
		tagged := porttest.SampleUpload("b", "tagged-"+name, serial+1)
		tagged.Tags = map[string]string{"stage": "draft"}
		return map[string]func() error{
			"a sub-bucket": func() error {
				return s.PutSubBucket(ctx, "b", bucket.SubBucket{Name: name, CreatedAt: created}, audit.Record{})
			},
			"a tag definition": func() error {
				return s.PutTagDefinition(ctx, tagging.Definition{Key: name, CreatedAt: created}, audit.Record{})
			},
			"tag rules": func() error { return s.SetBucketConfig(ctx, "b", bucket.ConfigTagRules, rules) },
			"reads": func() error {
				return s.AddObjectReads(ctx, ports.ReadBatch{Node: s.NodeID(), Boot: 1, Seq: uint64(serial + 1), Items: []ports.ObjectRead{
					{Bucket: "b", Key: read.Stored.Key, Version: read.Stored.Ref(), VersionID: read.Stored.VersionID, Read: object.Read{Who: "user/" + name, Downloads: 1}},
				}})
			},
			"an upload with tags": func() error { return s.CreateUpload(ctx, tagged) },
		}
	}
	// putAndComplete makes a version each way one is made, saying who
	// makes it, and returns who the store recorded.
	putAndComplete := func(s *Store, serial uint8) (string, string) {
		t.Helper()
		v := porttest.SampleVersion("b", fmt.Sprintf("put-%d", serial), serial+1)
		v.CreatedBy = "user/albie"
		put, err := s.PutVersion(ctx, v)
		if err != nil {
			t.Fatalf("step %d: PutVersion that says who: %v", serial, err)
		}
		u := porttest.SampleUpload("b", fmt.Sprintf("upload-%d", serial), serial+100)
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatalf("step %d: CreateUpload: %v", serial, err)
		}
		part := porttest.SamplePart(u, 1, 10, 0)
		if _, err := s.PutPart(ctx, "b", u.Key, u.ID, part); err != nil {
			t.Fatalf("step %d: PutPart: %v", serial, err)
		}
		part.Seal = bytes.Repeat([]byte{1}, 32)
		completed, err := s.CompleteUpload(ctx, ports.Completion{
			Bucket: "b", Key: u.Key, ID: u.ID, VersionID: object.ID(bytes.Repeat([]byte{serial + 50}, object.IDSize)),
			ETag: "etag", At: created, CreatedBy: "key/AKID", Parts: []object.Part{part},
		})
		if err != nil {
			t.Fatalf("step %d: CompleteUpload that says who: %v", serial, err)
		}
		// What the answer says is what a read finds.
		for key, want := range map[string]string{v.Key: put.Stored.CreatedBy, u.Key: completed.Stored.CreatedBy} {
			if got, err := s.GetObject(ctx, "b", key); err != nil || got.CreatedBy != want {
				t.Errorf("step %d: %s is stored as made by %q (%v), the answer said %q", serial, key, got.CreatedBy, err, want)
			}
		}
		return put.Stored.CreatedBy, completed.Stored.CreatedBy
	}

	for i, id := range nodes {
		// The node is stopped and comes back with the release of schema 3.
		c.stop(id)
		c.mu.Lock()
		c.older[id], c.schema3[id] = false, true
		c.mu.Unlock()
		store := c.start(id, id != "s4")
		c.ready(id)

		// Twice: before the node has registered what it now applies, and
		// after, while older members remain.
		for _, registered := range []bool{false, true} {
			if registered {
				c.register(id)
				if i == len(nodes)-1 {
					break
				}
			}
			for what, write := range needsSchema3(store, small(i)) {
				if err := write(); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
					t.Fatalf("node %s on schema 3 (registered: %v), members on schema 2: %s = %v, want a definite %v",
						id, registered, what, err, domain.ErrUnavailable)
				}
			}
			// Who makes a version is not recorded yet, and the write
			// succeeds all the same.
			if byPut, byUpload := putAndComplete(store, small(2*i+map[bool]int{false: 0, true: 1}[registered])); byPut != "" || byUpload != "" {
				t.Fatalf("node %s, members on schema 2: versions recorded as made by %q and %q", id, byPut, byUpload)
			}
		}
		// Everything that both releases understand keeps working, on
		// every node, throughout - and what schema 3 keeps reads as
		// empty, not as an error.
		for _, other := range nodes {
			s := c.store(other)
			if _, err := s.PutVersion(ctx, porttest.SampleVersion("b", fmt.Sprintf("k-%s-%d", other, i), byte(i+1))); err != nil {
				t.Fatalf("upgrade step %d: PutVersion on %s: %v", i, other, err)
			}
			if err := s.SetBucketConfig(ctx, "b", bucket.ConfigCORS, fmt.Appendf(nil, `{"step":%d}`, i)); err != nil {
				t.Fatalf("upgrade step %d: SetBucketConfig on %s: %v", i, other, err)
			}
			if err := s.Check(ctx); err != nil {
				t.Fatalf("upgrade step %d: node %s is not healthy: %v", i, other, err)
			}
		}
		if subs, err := store.ListSubBuckets(ctx, "b"); err != nil || len(subs) != 0 {
			t.Errorf("upgrade step %d: sub-buckets = %v, %v", i, subs, err)
		}
		if definitions, err := store.ListTagDefinitions(ctx); err != nil || len(definitions) != 0 {
			t.Errorf("upgrade step %d: tag definitions = %v, %v", i, definitions, err)
		}
		if access, err := store.ObjectAccess(ctx, "b", read.Stored.Key, read.Stored.Ref()); err != nil || !access.Empty() {
			t.Errorf("upgrade step %d: record of reads = %+v, %v", i, access, err)
		}
		if got, err := store.GetBucketConfig(ctx, "b", bucket.ConfigTagRules); err != nil || got != nil {
			t.Errorf("upgrade step %d: tag rules = %s, %v", i, got, err)
		}
	}

	// All four run that release and have said so. Nothing of schema 3 was
	// written yet: every state is still one the release before opens, and
	// the upgrade could be undone.
	for _, id := range nodes {
		eventually(t, "node "+id+" to see every member on schema 3", func() bool {
			level, err := c.store(id).entryVersion()
			return err == nil && level == entrySchema3
		})
		if got := stateSchema(t, c.store(id).fsm); got != stateSchemaTimed {
			t.Errorf("node %s: state schema %d before schema 3 was used, want %d", id, got, stateSchemaTimed)
		}
		if got := rawState(t, c.store(id).fsm, schema3Buckets()...); len(got) != 0 {
			t.Errorf("node %s holds %v before schema 3 was used", id, got)
		}
	}

	// Now it is in use, through every node.
	for i, id := range nodes {
		store := c.store(id)
		for what, write := range needsSchema3(store, small(10+i)) {
			if err := write(); err != nil {
				t.Fatalf("after the upgrade, on %s: %s: %v", id, what, err)
			}
		}
		if byPut, byUpload := putAndComplete(store, small(20+i)); byPut != "user/albie" || byUpload != "key/AKID" {
			t.Errorf("after the upgrade, on %s: versions recorded as made by %q and %q", id, byPut, byUpload)
		}
	}
	want := map[string]string{}
	for _, id := range nodes {
		store := c.store(id)
		// A read through the node waits until it has applied everything.
		subs, err := store.ListSubBuckets(ctx, "b")
		if err != nil || len(subs) != len(nodes) {
			t.Errorf("node %s: sub-buckets = %v, %v", id, subs, err)
		}
		if definitions, err := store.ListTagDefinitions(ctx); err != nil || len(definitions) != len(nodes) {
			t.Errorf("node %s: tag definitions = %v, %v", id, definitions, err)
		}
		access, err := store.ObjectAccess(ctx, "b", read.Stored.Key, read.Stored.Ref())
		if err != nil || access.Downloads != int64(len(nodes)) || len(access.Readers) != len(nodes) {
			t.Errorf("node %s: record of reads = %+v, %v", id, access, err)
		}
		if got, err := store.GetBucketConfig(ctx, "b", bucket.ConfigTagRules); err != nil || !bytes.Equal(got, rules) {
			t.Errorf("node %s: tag rules = %s, %v", id, got, err)
		}
		if got, err := store.GetBucketConfig(ctx, "b", bucket.ConfigPolicy); err != nil || string(got) != `{"from":"schema 2"}` {
			t.Errorf("node %s: the policy written before the upgrade = %s, %v", id, got, err)
		}
		if got := stateSchema(t, store.fsm); got != stateSchema3 {
			t.Errorf("node %s: state schema %d after schema 3 was used", id, got)
		}
		// Every replica holds the same bytes: the records of reads, with
		// the leader's time in them, are computed from the log alone.
		got := rawState(t, store.fsm, schema3Buckets()...)
		if len(want) == 0 {
			want = got
		}
		if len(got) < 4*len(nodes) || !reflect.DeepEqual(got, want) {
			t.Errorf("node %s holds other records than %s:\n%v\n%v", id, nodes[0], got, want)
		}
	}
}

// TestSchema3WhenAMemberHasNotRegistered: once the state holds what only
// schema 3 expresses, no member of the release before can be in the cluster
// - it stopped at the first such entry. So a member that has not said which
// schema it applies - its record was removed, or it was just added - does
// not take the cluster back to schema 2, where sub-buckets, the catalogue
// and the records of reads could no longer be written.
func TestSchema3WhenAMemberHasNotRegistered(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	c.register("m1", "m2", "m3", "s4")
	store := c.store("m1")
	eventually(t, "m1 to see every member on the newest schema", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == MetadataVersion
	})
	define := func(s *Store, key string) error {
		return s.PutTagDefinition(ctx, tagging.Definition{Key: key, CreatedAt: time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)}, audit.Record{})
	}
	// Before anything of schema 3 is in the state, a member whose record
	// is gone holds the cluster back - it might be of the release before.
	if err := store.RemoveNode(ctx, "s4"); err != nil {
		t.Fatal(err)
	}
	// (Whether m1 leads or not, and so whether it knows of the removal
	// yet: one that does not is told by the leader, and says the same.)
	if err := define(store, "held-back"); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrUnsupportedFormat) || errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Fatalf("schema 3 with an unregistered member, never used before = %v, want a definite %v and nothing else", err, domain.ErrUnavailable)
	}
	c.register("s4")
	eventually(t, "schema 3 to be used", func() bool { return define(store, "first") == nil })

	// From now on it cannot be.
	if err := store.RemoveNode(ctx, "s4"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m1", "s4"} {
		if err := define(c.store(id), "through-"+id); err != nil {
			t.Errorf("schema 3 through %s with an unregistered member, after it was used = %v", id, err)
		}
		v := porttest.SampleVersion("b-"+id, "k", 1)
		v.CreatedBy = "user/albie"
		if err := c.store(id).CreateBucket(ctx, bucket.Bucket{Name: v.Bucket}); err != nil {
			t.Fatal(err)
		}
		if put, err := c.store(id).PutVersion(ctx, v); err != nil || put.Stored.CreatedBy != "user/albie" {
			t.Errorf("a put through %s that says who = made by %q, %v", id, put.Stored.CreatedBy, err)
		}
	}
	if definitions, err := c.store("s4").ListTagDefinitions(ctx); err != nil || len(definitions) != 3 {
		t.Errorf("the catalogue = %+v, %v; want three definitions", definitions, err)
	}
}

// behindLeader is the leader client of a node that knows the cluster less
// well than its leader does: whatever it proposes above level is refused as
// the leader refuses an entry above the level of the cluster, and arrives as
// it does from another node - by the domain errors it wraps and its message.
// Everything else reaches the leader.
type behindLeader struct {
	LeaderClient
	level byte

	mu sync.Mutex
	// schemas are the schemas of the entries the node proposed, in order.
	schemas []byte
}

func (b *behindLeader) Propose(ctx context.Context, leaderID string, data []byte) ([]byte, error) {
	b.mu.Lock()
	b.schemas = append(b.schemas, data[0])
	b.mu.Unlock()
	if data[0] > b.level {
		refusal := aboveLevel(data[0], b.level)
		return nil, domain.FromCodes(domain.Codes(refusal), "node "+leaderID+": "+refusal.Error())
	}
	return b.LeaderClient.Propose(ctx, leaderID, data)
}

// proposed returns the schemas of the entries proposed since the last call.
func (b *behindLeader) proposed() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.schemas
	b.schemas = nil
	return out
}

// TestAProposerBehindTheLeaderWritesBelowTheRefusedSchema: a node that does
// not lead may know the cluster a moment late, and write an entry in a schema
// the cluster no longer - or not yet - writes. The leader refuses it, having
// logged nothing. The node then does what it would have done had it known: a
// put or a completion goes without saying who made the version and succeeds
// (ADR-0016: nothing is refused that worked before); what cannot go without
// schema 3 fails as "unavailable", which a caller may try again - never as a
// format this binary does not understand, which nobody tries again.
//
// The members run the release of schema 4: with this one the bucket below
// is an entry of schema 5 (ADR-0023), and the state would say 5 before
// schema 3 was looked at. A proposer of schema 5 behind its leader is
// TestALeaderRefusesAnEntryOfSchema5BelowLevel5.
func TestAProposerBehindTheLeaderWritesBelowTheRefusedSchema(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.allOfSchema4("m1", "m2", "m3", "s4")
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	c.register("m1", "m2", "m3", "s4")
	store := c.store("s4")
	eventually(t, "s4 to see every member on schema 4", func() bool {
		level, err := store.entryVersion()
		return err == nil && level == entrySchema4
	})
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "b"}); err != nil {
		t.Fatal(err)
	}
	// From here on s4 believes the cluster to be at schema 4, and its
	// leader says 2. (s4 has no vote and never leads: every proposal of
	// its own goes through this client.)
	behind := &behindLeader{LeaderClient: store.leader, level: entrySchemaTimed}
	store.leader = behind

	v := porttest.SampleVersion("b", "by-put", 1)
	v.CreatedBy = "user/albie"
	put, err := store.PutVersion(ctx, v)
	if err != nil || put.Stored.CreatedBy != "" {
		t.Fatalf("a put that says who, through a node behind its leader = made by %q, %v; want it made, by nobody", put.Stored.CreatedBy, err)
	}
	// As schema 4, which a put is written in at that level (ADR-0019);
	// then as schema 3, which it needs to say who; then without.
	if got := behind.proposed(); len(got) != 3 || got[0] != entrySchema4 || got[1] != entrySchema3 || got[2] > entrySchemaTimed {
		t.Errorf("the put was proposed in the schemas %v, want 4, 3 and then one the leader takes", got)
	}
	if got, err := store.GetObject(ctx, "b", "by-put"); err != nil || got.CreatedBy != "" || got.VersionID != v.VersionID {
		t.Errorf("the version that was put = %+v, %v", got, err)
	}

	u := porttest.SampleUpload("b", "by-upload", 2)
	if err := store.CreateUpload(ctx, u); err != nil {
		t.Fatal(err)
	}
	part := porttest.SamplePart(u, 1, 10, 0)
	if _, err := store.PutPart(ctx, "b", u.Key, u.ID, part); err != nil {
		t.Fatal(err)
	}
	behind.proposed()
	part.Seal = bytes.Repeat([]byte{1}, 32)
	completed, err := store.CompleteUpload(ctx, ports.Completion{
		Bucket: "b", Key: u.Key, ID: u.ID, VersionID: object.ID(bytes.Repeat([]byte{9}, object.IDSize)), ETag: "e-1",
		At: time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC), Parts: []object.Part{part}, CreatedBy: "key/AKID",
	})
	if err != nil || completed.Stored.CreatedBy != "" {
		t.Fatalf("a completion that says who, through a node behind its leader = made by %q, %v; want it made, by nobody", completed.Stored.CreatedBy, err)
	}
	if got := behind.proposed(); len(got) != 3 || got[0] != entrySchema4 || got[1] != entrySchema3 || got[2] != entrySchemaTimed {
		t.Errorf("the completion was proposed in the schemas %v, want 4, 3 and then 2", got)
	}

	tagged := porttest.SampleUpload("b", "tagged", 3)
	tagged.Tags = map[string]string{"stage": "draft"}
	rules, err := bucket.TagRules{Lowercase: true}.Document()
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	for what, write := range map[string]func() error{
		"a sub-bucket": func() error {
			return store.PutSubBucket(ctx, "b", bucket.SubBucket{Name: "reports", CreatedAt: created}, audit.Record{})
		},
		"a tag definition": func() error {
			return store.PutTagDefinition(ctx, tagging.Definition{Key: "stage", CreatedAt: created}, audit.Record{})
		},
		"tag rules": func() error { return store.SetBucketConfig(ctx, "b", bucket.ConfigTagRules, rules) },
		"reads": func() error {
			return store.AddObjectReads(ctx, ports.ReadBatch{Node: "s4", Boot: 1, Seq: 1, Items: []ports.ObjectRead{
				{Bucket: "b", Key: v.Key, Version: put.Stored.Ref(), VersionID: put.Stored.VersionID, Read: object.Read{Who: "user/albie", Downloads: 1}},
			}})
		},
		"an upload with tags": func() error { return store.CreateUpload(ctx, tagged) },
	} {
		behind.proposed()
		err := write()
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrUnsupportedFormat) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("%s through a node behind its leader = %v, want a definite %v and nothing else", what, err, domain.ErrUnavailable)
		}
		// Sent once as schema 3: when the leader has said that the cluster
		// is not at schema 3, the same entry is not sent again. (A batch
		// of reads is sent as schema 4 before that, as it is written at
		// the level s4 believed in.)
		want := []byte{entrySchema3}
		if what == "reads" {
			want = []byte{entrySchema4, entrySchema3}
		}
		if got := behind.proposed(); !bytes.Equal(got, want) {
			t.Errorf("%s was proposed in the schemas %v, want %v and no more", what, got, want)
		}
	}
	// Nothing of schema 3 was logged: every state is still one the release
	// before opens.
	for _, id := range []string{"m1", "m2", "m3", "s4"} {
		c.ready(id)
		if got := stateSchema(t, c.store(id).fsm); got != stateSchemaTimed {
			t.Errorf("node %s: state schema %d, want %d", id, got, stateSchemaTimed)
		}
	}

	// A leader that refuses whatever it is sent - which none does - is not
	// asked for ever: the attempts end, and as "unavailable".
	behind.mu.Lock()
	behind.level = 0
	behind.mu.Unlock()
	behind.proposed()
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "never"}); !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Errorf("a change the leader refuses in every schema = %v, want a definite %v", err, domain.ErrUnavailable)
	}
	if got := behind.proposed(); len(got) == 0 || len(got) > entrySchema4 {
		t.Errorf("that change was proposed %d times, want at most once a schema", len(got))
	}
}

// TestTheLeaderRefusesAnEntryAboveTheLevelAsUnavailable: what the leader
// says to an entry written in a schema the cluster does not write: that it
// was not logged and can be tried again - in a way its proposer knows from
// every other refusal, also after the error has crossed to another node.
func TestTheLeaderRefusesAnEntryAboveTheLevelAsUnavailable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	c.form(nodes[:3], nodes[3:])
	c.register(nodes...)
	// The record of a member goes: the cluster is at schema 2 again, and
	// the node that committed the removal - the leader - knows at once.
	if err := c.store("m1").RemoveNode(ctx, "s4"); err != nil {
		t.Fatal(err)
	}
	data, err := encodeEntry(entry{Type: cmdPutTagDefinition, PutTagDefinition: &tagDefinitionCmd{Definition: tagDefinitionRecord{Key: "stage"}}}, entrySchema3)
	if err != nil {
		t.Fatal(err)
	}
	var refusal error
	eventually(t, "the leader to answer", func() bool {
		_, refusal = c.store(c.leader()).ProposeLocal(ctx, data)
		return !errors.Is(refusal, domain.ErrNotLeader)
	})
	if !errors.Is(refusal, domain.ErrUnavailable) || errors.Is(refusal, domain.ErrOutcomeUnknown) || !isAboveLevel(refusal) {
		t.Fatalf("an entry of schema 3 in a cluster at schema 2 = %v, want a definite %v that says it is for the schema", refusal, domain.ErrUnavailable)
	}
	if arrived := domain.FromCodes(domain.Codes(refusal), refusal.Error()); !isAboveLevel(arrived) || !errors.Is(arrived, domain.ErrUnavailable) {
		t.Errorf("the refusal as it arrives from another node = %v (codes %v): its proposer does not know it", arrived, domain.Codes(refusal))
	}
	// No other failure of a proposal is taken for it.
	for _, other := range []error{
		nil, domain.ErrUnavailable, domain.ErrNotLeader, domain.ErrUnsupportedFormat,
		fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, refusal),
	} {
		if isAboveLevel(other) {
			t.Errorf("%v is taken for a refusal of the schema", other)
		}
	}
	// Through every node, whatever each knows of the removal by now, the
	// write is refused in the same words.
	for _, id := range nodes {
		err := c.store(id).PutTagDefinition(ctx, tagging.Definition{Key: "stage"}, audit.Record{})
		if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrUnsupportedFormat) || errors.Is(err, domain.ErrOutcomeUnknown) {
			t.Errorf("schema 3 through %s with an unregistered member = %v, want a definite %v and nothing else", id, err, domain.ErrUnavailable)
		}
	}
	for _, id := range nodes {
		c.ready(id)
		if got := stateSchema(t, c.store(id).fsm); got != stateSchemaTimed {
			t.Errorf("node %s: state schema %d after refusals, want %d", id, got, stateSchemaTimed)
		}
	}
}

// TestEventsComeFromAppliedEntries: every node derives the same events, with
// the same IDs, from the entries it applies - once each, in order, only for
// changes that took effect, and not again when a node restarts.
func TestEventsComeFromAppliedEntries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	nodes := []string{"m1", "m2", "m3", "s4"}
	c.form(nodes[:3], nodes[3:])

	store := c.store("s4")
	version := porttest.SampleVersion("bkt", "k", 1)
	steps := []func() error{
		func() error {
			return store.CreateBucket(ctx, bucket.Bucket{Name: "bkt", CreatedAt: time.Unix(1000, 0)})
		},
		func() error { _, err := store.PutVersion(ctx, version); return err },
		func() error { _, err := store.DeleteObject(ctx, "bkt", "k", ports.DeleteOptions{}); return err },
		func() error { return store.DeleteBucket(ctx, "bkt") },
		func() error {
			return store.SetNode(ctx, cluster.Node{ID: "s4", RPCAddr: "a:1", Roles: cluster.Roles{cluster.RoleStorage}, MetadataVersion: 1})
		},
		func() error { return store.RemoveNode(ctx, "s4") },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	// Refusals and changes that change nothing are not events.
	if err := store.DeleteBucket(ctx, "bkt"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatal(err)
	}
	if err := store.RemoveNode(ctx, "s4"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteObject(ctx, "bkt", "k", ports.DeleteOptions{}); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Fatal(err)
	}

	want := []string{
		ports.EventBucketCreated, ports.EventObjectCreated, ports.EventObjectDeleted, ports.EventBucketDeleted,
		ports.EventNodeRegistered, ports.EventNodeRemoved,
	}
	var reference []ports.Event
	for _, id := range nodes {
		c.ready(id)
		recorded := c.events[id]
		eventually(t, "the events on "+id, func() bool { return len(recorded.all()) >= len(want) })
		events := recorded.all()
		var types []string
		for i, e := range events {
			types = append(types, e.Type)
			if i > 0 && e.Sequence <= events[i-1].Sequence {
				t.Errorf("node %s: events out of order: %d after %d", id, e.Sequence, events[i-1].Sequence)
			}
		}
		if !slices.Equal(types, want) {
			t.Fatalf("node %s: events %v, want %v", id, types, want)
		}
		if reference == nil {
			reference = events
			continue
		}
		for i := range events {
			if !reflect.DeepEqual(events[i], reference[i]) {
				t.Errorf("node %s: event %d is %+v, on the first node %+v", id, i, events[i], reference[i])
			}
		}
	}
	created, ok := reference[1].Data.(ports.ObjectEvent)
	if !ok || created.Key != "k" || created.VersionID != object.NullVersion || created.Size != version.Size {
		t.Errorf("object-created payload = %+v", reference[1].Data)
	}
	if !reference[0].Time.Equal(time.Unix(1000, 0)) {
		t.Errorf("bucket-created time = %v, want the creation time of the bucket", reference[0].Time)
	}

	// A restart replays the log; the state already has those entries, and
	// no event is published a second time.
	c.stop("m2")
	c.start("m2", true)
	c.ready("m2")
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "after-restart"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new event on m2", func() bool { return len(c.events["m2"].all()) > len(want) })
	if events := c.events["m2"].all(); len(events) != len(want)+1 || events[len(want)].Type != ports.EventBucketCreated {
		t.Errorf("after a restart m2 has %d events, want %d", len(events), len(want)+1)
	}
}

// TestANodeFarBehindIsSentTheSnapshot: a node was away for longer than the log
// reaches back. The leader sends it a snapshot, which replaces its state
// while the node is running; afterwards it has everything, and reads on it
// are as current as anywhere.
func TestANodeFarBehindIsSentTheSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	if err := c.store("m1").CreateBucket(ctx, bucket.Bucket{Name: "bkt"}); err != nil {
		t.Fatal(err)
	}
	c.stop("s4")

	versions := map[string]string{}
	for i := range 200 {
		version := porttest.SampleVersion("bkt", fmt.Sprintf("k%03d", i), byte(i%251))
		// On a busy machine the leader can change in the middle of two
		// hundred writes. Putting the same version again is harmless, so an
		// unknown outcome is simply tried again.
		for attempt := 0; ; attempt++ {
			_, err := c.store("m1").PutVersion(ctx, version)
			if err == nil {
				break
			}
			if attempt == 20 || (!errors.Is(err, domain.ErrOutcomeUnknown) && !errors.Is(err, domain.ErrUnavailable)) {
				t.Fatal(err)
			}
		}
		versions[version.Key] = version.VersionID.String()
	}
	// Every voter snapshots and truncates its log to a few entries.
	for _, id := range []string{"m1", "m2", "m3"} {
		if err := c.store(id).Snapshot(); err != nil {
			t.Fatalf("Snapshot on %s: %v", id, err)
		}
	}

	returned := c.start("s4", false)
	c.ready("s4")
	for key, want := range versions {
		got, err := returned.GetObject(ctx, "bkt", key)
		if err != nil || got.VersionID.String() != want {
			t.Fatalf("%s on the node that was sent the snapshot: %s, %v", key, got.VersionID, err)
		}
	}
	// And it keeps up from there.
	last := porttest.SampleVersion("bkt", "after", 9)
	if _, err := c.store("m2").PutVersion(ctx, last); err != nil {
		t.Fatal(err)
	}
	if got, err := returned.GetObject(ctx, "bkt", "after"); err != nil || got.VersionID != last.VersionID {
		t.Errorf("a write after the snapshot, read on that node: %v", err)
	}
	if applied, err := returned.AppliedIndex(); err != nil || applied < 200 {
		t.Errorf("AppliedIndex = %d, %v", applied, err)
	}
}

// TestNodeKeepsItsName: Raft and the drive topology know a node by the name
// of its first start.
func TestNodeKeepsItsName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	open := func(id string) (*Store, error) {
		return Open(t.Context(), Config{
			Dir: dir, Logger: slog.New(slog.DiscardHandler), Entropy: rand.Reader, NodeID: id,
			Timing: Timing{Heartbeat: 50 * time.Millisecond, Election: 50 * time.Millisecond, LeaderLease: 50 * time.Millisecond, Commit: 5 * time.Millisecond},
		})
	}
	store, err := open("node-a")
	if err != nil || store.NodeID() != "node-a" {
		t.Fatalf("Open: %v", err)
	}
	if store.Leader() != "node-a" || !store.IsLeader() {
		t.Errorf("a node on its own leads its group: leader %q", store.Leader())
	}
	_ = store.Close()
	if _, err := open("node-b"); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Open under another name = %v, want %v", err, domain.ErrInvalidArgument)
	}
	again, err := open("")
	if err != nil || again.NodeID() != "node-a" {
		t.Errorf("Open without a name: %v", err)
	}
	if again != nil {
		_ = again.Close()
	}
	if _, err := Open(t.Context(), Config{Dir: t.TempDir(), Logger: slog.New(slog.DiscardHandler), Entropy: rand.Reader, NodeID: "Bad Name"}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Open with an invalid name = %v, want %v", err, domain.ErrInvalidArgument)
	}
}

// TestALeaderMustBeConfirmedByVoters: the read index is only as good as the
// proof that the node giving it still leads. That proof is a majority of the
// VOTERS saying they are in the leader's term. Nodes without a vote do not
// count, however many of them answer: a leader that has lost the other
// voters but still reaches storage nodes may have been replaced without
// knowing, and must answer no read - on itself or for anybody else.
func TestALeaderMustBeConfirmedByVoters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, []string{"s4", "s5"})
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "bkt"}); err != nil {
		t.Fatal(err)
	}
	leader := c.leader()
	var voters []string
	for _, id := range []string{"m1", "m2", "m3"} {
		if id != leader {
			voters = append(voters, id)
		}
	}

	// One other voter confirms: a majority of three with the leader itself.
	c.mu.Lock()
	c.deaf[voters[0]] = true
	c.mu.Unlock()
	for _, id := range []string{leader, "s4", "s5"} {
		if _, err := c.store(id).GetBucket(ctx, "bkt"); err != nil {
			t.Fatalf("read on %s with one voter silent: %v", id, err)
		}
	}

	// No other voter confirms. Raft still replicates to everybody and both
	// storage nodes would answer - which proves nothing.
	c.mu.Lock()
	c.deaf[voters[1]] = true
	c.mu.Unlock()
	for _, id := range []string{leader, "s4", "s5"} {
		if _, err := c.store(id).GetBucket(ctx, "bkt"); !errors.Is(err, domain.ErrUnavailable) && !errors.Is(err, domain.ErrNotLeader) {
			t.Fatalf("read on %s with no voter confirming the leader = %v, want it refused", id, err)
		}
	}
	if _, err := c.store(leader).ReadIndexLocal(ctx); !errors.Is(err, domain.ErrNotLeader) {
		t.Errorf("ReadIndexLocal without confirmation = %v, want %v", err, domain.ErrNotLeader)
	}

	c.mu.Lock()
	c.deaf = map[string]bool{}
	c.mu.Unlock()
	if _, err := c.store("s5").GetBucket(ctx, "bkt"); err != nil {
		t.Errorf("read once the voters answer again: %v", err)
	}
}

// TestANewLeaderAnswersOnlyWhenItHasCaughtUp: a change is acknowledged when
// the leader has applied it; the other voters have it in their logs and may
// be far from having applied it. When one of them becomes leader, its first
// read must wait until it has: answering from its state as it is would hide
// changes that were acknowledged under the old leader.
func TestANewLeaderAnswersOnlyWhenItHasCaughtUp(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, nil)
	first := c.leader()
	if err := c.store(first).CreateBucket(ctx, bucket.Bucket{Name: "bkt"}); err != nil {
		t.Fatal(err)
	}
	c.ready("m1", "m2", "m3")

	// The other two apply slowly from here on.
	for _, id := range []string{"m1", "m2", "m3"} {
		if id != first {
			slow := c.store(id).fsm
			slow.mu.Lock()
			slow.beforeApply = func() { time.Sleep(150 * time.Millisecond) }
			slow.mu.Unlock()
		}
	}
	var last string
	for i := range 30 {
		version := porttest.SampleVersion("bkt", fmt.Sprintf("k%02d", i), 7)
		if _, err := c.store(first).PutVersion(ctx, version); err != nil {
			t.Fatal(err)
		}
		last = version.Key
	}
	// All thirty are acknowledged. The leader goes; a slow node takes over
	// with most of them still to apply.
	c.stop(first)
	next := c.leader()
	if _, err := c.store(next).GetObject(ctx, "bkt", last); err != nil {
		t.Fatalf("the first read on the new leader did not see a change acknowledged under the old one: %v", err)
	}
	for i := range 30 {
		if _, err := c.store(next).GetObject(ctx, "bkt", fmt.Sprintf("k%02d", i)); err != nil {
			t.Fatalf("k%02d on the new leader: %v", i, err)
		}
	}
}

// TestSubject: what an entry is about, for the node that must decide whether
// its proposer may propose it.
func TestSubject(t *testing.T) {
	t.Parallel()
	store := openStore(t, t.TempDir())
	tests := []struct {
		entry                     entry
		registers, remove, counts string
	}{
		{entry{Type: cmdSetNode, SetNode: &nodeRecord{ID: "n1"}}, "n1", "", ""},
		{entry{Type: cmdRemoveNode, RemoveNode: &removeNodeCmd{ID: "n2"}}, "", "n2", ""},
		{entry{Type: cmdCreateBucket, CreateBucket: &bucketRecord{Name: "b"}}, "", "", ""},
		{entry{Type: cmdDeleteObject, DeleteObject: &deleteObjectCmd{Bucket: "b", Key: "k"}}, "", "", ""},
		// A batch of reads is its node's, whatever is in it.
		{entry{Type: cmdAddReads, AddReads: &addReadsCmd{Node: "n3", Boot: 1, Seq: 1}}, "", "", "n3"},
		{entry{Type: cmdAddReads, AddReads: &addReadsCmd{Node: "n4", Items: []readItem{{Bucket: "b", Key: "k", Who: "n1"}}}}, "", "", "n4"},
		{entry{Type: cmdPutTagDefinition, PutTagDefinition: &tagDefinitionCmd{Definition: tagDefinitionRecord{Key: "n1"}}}, "", "", ""},
	}
	for _, tt := range tests {
		data, err := encodeEntry(tt.entry, versionOf(tt.entry))
		if err != nil {
			t.Fatal(err)
		}
		registers, removes, counts, err := store.Subject(data)
		if err != nil || registers != tt.registers || removes != tt.remove || counts != tt.counts {
			t.Errorf("Subject(%s) = %q, %q, %q, %v", tt.entry.Type, registers, removes, counts, err)
		}
	}
	if _, _, _, err := store.Subject([]byte("not an entry")); !errors.Is(err, domain.ErrUnsupportedFormat) {
		t.Errorf("Subject of garbage = %v", err)
	}
}

// TestIAMOnEveryNodeOfACluster: the whole IAM, audit and session contract,
// asked of a node that neither leads nor votes.
func TestIAMOnEveryNodeOfACluster(t *testing.T) {
	t.Parallel()
	porttest.IAMContract(t, func(t *testing.T) porttest.IAM {
		c := newTestCluster(t)
		c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
		// Every member registers, as cactusfs does when it starts, so
		// that what only this release writes (schema 7) may be written.
		c.register("m1", "m2", "m3", "s4")
		eventually(t, "the node to see every member on this release's schema", func() bool {
			level, err := c.store("s4").entryVersion()
			return err == nil && level == MetadataVersion
		})
		return c.store("s4")
	})
}

// steppedClock is a clock a test moves by hand.
type steppedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *steppedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *steppedClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// TestTheLeaderStampsEntries: the time of an entry is the leader's, whoever
// proposed it; a member that has not said it applies schema 2 holds the
// cluster at schema 1, where entries carry no time.
func TestTheLeaderStampsEntries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	stateOf := func(id string) (uint64, time.Time) {
		var schema uint64
		var at time.Time
		if err := c.store(id).fsm.view(func(tx *bbolt.Tx) error {
			schema, at = binary.BigEndian.Uint64(tx.Bucket(metaBucket()).Get(schemaKey())), readTime(tx)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return schema, at
	}
	// Nobody has registered: every entry is of schema 1.
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "before"}); err != nil {
		t.Fatal(err)
	}
	if schema, at := stateOf(c.leader()); schema != stateSchemaVersion || !at.IsZero() {
		t.Fatalf("with unregistered members: state schema %d, time %v", schema, at)
	}
	c.register("m1", "m2", "m3", "s4")

	noon := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	clocks := map[string]*steppedClock{}
	for _, id := range []string{"m1", "m2", "m3", "s4"} {
		clocks[id] = &steppedClock{now: noon.Add(-1000 * time.Hour)} // nobody's clock but the leader's counts
		c.store(id).clock = clocks[id]
	}
	leader := c.leader()
	clocks[leader].set(noon)
	eventually(t, "entries to be stamped", func() bool {
		if err := c.store("s4").SetNode(ctx, cluster.Node{ID: "s4", RPCAddr: "s4:9002", Roles: cluster.AllRoles(), MetadataVersion: MetadataVersion}); err != nil {
			return false
		}
		_, at := stateOf(leader)
		return at.Equal(noon)
	})
	// The leader's clock jumps back; time in the state does not.
	clocks[leader].set(noon.Add(-time.Hour))
	// s4 writes the bucket in the schema it believes the cluster takes, and
	// learns of the last registration when it has applied that entry: one
	// written a moment before would be of a schema below 5 for good. (Every
	// member runs this release: the level is its own, of which a bucket
	// needs schema 5.)
	eventually(t, "s4 to see every member on this release", func() bool {
		level, err := c.store("s4").entryVersion()
		return err == nil && level == MetadataVersion
	})
	if err := c.store("s4").CreateBucket(ctx, bucket.Bucket{Name: "after-the-jump"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m1", "m2", "m3", "s4"} {
		// (The bucket is an entry of schema 5 once every member has
		// registered it, ADR-0023, and the state says so.)
		eventually(t, "node "+id+" to have the leader's time", func() bool {
			schema, at := stateOf(id)
			return schema == stateSchema5 && at.Equal(noon)
		})
	}
}

// TestVersionsWhenAMemberHasNotRegistered: once a bucket keeps versions, the
// cluster holds what only schema 2 expresses, and a member that has not said
// which schema it applies - one that was just added, or one whose record was
// removed - cannot take it back to schema 1: deletes still make markers and
// puts are still stamped.
//
// The members run the release of schema 3: a put of this one is an entry of
// schema 4 once all have registered (ADR-0019), and the state would hold
// what only schema 4 expresses - which TestSchema4WhenAMemberHasNotRegistered
// is about.
func TestVersionsWhenAMemberHasNotRegistered(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newTestCluster(t)
	for _, id := range []string{"m1", "m2", "m3", "s4"} {
		c.schema3[id] = true
	}
	c.form([]string{"m1", "m2", "m3"}, []string{"s4"})
	c.register("m1", "m2", "m3", "s4")
	store := c.store("m1")
	// The last registration was committed through s4; m1 learns of it when
	// it has applied that entry, which on a busy machine is a moment later.
	// Until then it says, rightly, that the cluster is being upgraded. So
	// does s4, which deletes below: until it has applied every
	// registration it writes schema 1, and - should it not yet have
	// applied the entries that make the state one of schema 2 when its
	// view of the members is taken from it by the removal below - refuses
	// the delete for its schema. Both are waited for: once s4 sees every
	// member, it has either not applied the removal (and writes schema 2)
	// or has applied all that came before it, versioning included.
	for _, id := range []string{"m1", "s4"} {
		node := c.store(id)
		eventually(t, id+" to see every member on schema 2", func() bool {
			level, err := node.entryVersion()
			return err == nil && level >= entrySchemaTimed
		})
	}
	if err := store.CreateBucket(ctx, bucket.Bucket{Name: "ver"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning(ctx, "ver", bucket.VersioningEnabled); err != nil {
		t.Fatal(err)
	}
	first := porttest.SampleVersion("ver", "k", 1)
	if _, err := store.PutVersion(ctx, first); err != nil {
		t.Fatal(err)
	}
	// s4's record goes; s4 is still a member of the group.
	if err := store.RemoveNode(ctx, "s4"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m1", "s4"} {
		marker := object.ID(bytes.Repeat([]byte{0x70 + id[1]}, object.IDSize))
		deleted, err := c.store(id).DeleteObject(ctx, "ver", "k", ports.DeleteOptions{MarkerID: marker, At: time.Now()})
		if err != nil || deleted.Marker == nil || deleted.Removed != nil {
			t.Fatalf("delete through %s with an unregistered member = %+v, %v; want a delete marker", id, deleted, err)
		}
	}
	if _, err := store.GetVersion(ctx, "ver", "k", first.Ref()); err == nil {
		// first was put while Enabled, so it has an ID of its own.
		t.Log("the version is still there")
	}
	second := porttest.SampleVersion("ver", "k", 3)
	put, err := c.store("s4").PutVersion(ctx, second)
	if err != nil || !put.Stored.Versioned || put.Removed != nil {
		t.Fatalf("put with an unregistered member = %+v, %v", put, err)
	}
	// Still stamped by the leader.
	var schema uint64
	var at time.Time
	if err := c.store(c.leader()).fsm.view(func(tx *bbolt.Tx) error {
		schema, at = binary.BigEndian.Uint64(tx.Bucket(metaBucket()).Get(schemaKey())), readTime(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if schema != stateSchemaTimed || time.Since(at) > time.Minute {
		t.Errorf("state schema %d, time of the newest entry %v: entries are no longer stamped", schema, at)
	}
	if got, err := store.GetVersion(ctx, "ver", "k", object.VersionRef{ID: first.VersionID}); err != nil || got.DataID != first.DataID {
		t.Errorf("the first version after two deletes and a put: %v", err)
	}
}
