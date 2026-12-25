package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/disk"
	"github.com/albievan/cactusfs/internal/adapters/nodetls"
	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// The sources of the gauges that say how the node is. Each stands between
// an adapter, which has an accessor, and the telemetry adapter, which has
// the interface it reads at a scrape; neither knows the other.

// raftGauges is the metadata store as the Raft gauges read it.
type raftGauges struct {
	store *raftmeta.Store
}

// RaftState implements telemetry.RaftSource.
func (g raftGauges) RaftState() (telemetry.RaftState, bool) {
	o, ok := g.store.Observe()
	if !ok {
		return telemetry.RaftState{}, false
	}
	return telemetry.RaftState{
		Leader: o.Leader, Term: o.Term, AppliedIndex: o.AppliedIndex, CommitIndex: o.CommitIndex, Voters: o.Voters,
		SchemaLevel: o.Level, SchemaSupported: o.Supported, StateSchema: o.StateSchema,
		CutRemovalFailures: o.CutRemovalFailures,
	}, true
}

// metadataLevel returns what tells the entry schema the deployment writes
// now, for the settings: the level the gauge cactusfs_metadata_schema_level
// shows, from the same reading of the store. It is 1 or more. The error
// wraps domain.ErrUnavailable when the store is closed or cannot tell, and
// the error of ctx when the reading - which waits for the lock of the state
// machine (raftmeta.Store.Observe) - took longer than the caller had.
func metadataLevel(store *raftmeta.Store) func(ctx context.Context) (int, error) {
	return func(ctx context.Context) (int, error) {
		type reading struct {
			observation raftmeta.Observation
			ok          bool
		}
		// Room for the one reading, so that one nobody waits for any more
		// can still finish and be forgotten.
		done := make(chan reading, 1)
		go func() {
			var r reading
			r.observation, r.ok = store.Observe()
			done <- r
		}()
		select {
		case r := <-done:
			if !r.ok {
				return 0, fmt.Errorf("metadata level: %w: the metadata store is closed", domain.ErrUnavailable)
			}
			if r.observation.Level < 1 {
				return 0, fmt.Errorf("metadata level: %w: the metadata store cannot tell", domain.ErrUnavailable)
			}
			return r.observation.Level, nil
		case <-ctx.Done():
			return 0, fmt.Errorf("metadata level: %w", ctx.Err())
		}
	}
}

// quotaGaugesReuse is how long a summary of the quotas is shown again
// before the buckets are read anew: the interval of the usage counter's
// look at every bucket (ADR-0023). A summary reads every bucket's record
// twice; scraped every few seconds on every node, it is read at most this
// often.
const quotaGaugesReuse = 10 * time.Second

// deliveryGauges is the delivery worker as the gauges of delivery read it:
// counts by kind and state, none of a target named. It says something on
// the node that leads only, once the outbox was read; the worker answers
// from memory.
type deliveryGauges struct {
	worker *app.DeliveryWorker
}

// DeliveryState implements telemetry.DeliverySource.
func (g deliveryGauges) DeliveryState() (telemetry.DeliveryState, bool) {
	s, ok := g.worker.Summary()
	if !ok {
		return telemetry.DeliveryState{}, false
	}
	out := telemetry.DeliveryState{
		Targets: map[string]map[string]int{}, OldestPending: map[string]time.Duration{}, Rows: s.Rows, Dropped: s.Dropped,
	}
	for kind, states := range s.Targets {
		out.Targets[string(kind)] = states
	}
	for kind, waited := range s.OldestPending {
		out.OldestPending[string(kind)] = waited
	}
	return out, true
}

// replicationGauges is the delivery worker and the resync worker as the
// gauges of replication read them (PLAN 8.1.7): the rows that wait for the
// targets of kind s3 - other deployments - all together, and the resyncs by
// state; no bucket or target named. It says something on the node that
// leads only, once the outbox was read; both workers answer from memory.
type replicationGauges struct {
	delivery *app.DeliveryWorker
	resync   *app.ResyncWorker
}

// ReplicationState implements telemetry.ReplicationSource.
func (g replicationGauges) ReplicationState() (telemetry.ReplicationState, bool) {
	s, ok := g.delivery.Summary()
	if !ok {
		return telemetry.ReplicationState{}, false
	}
	resyncs, ok := g.resync.Summary()
	if !ok {
		return telemetry.ReplicationState{}, false
	}
	return telemetry.ReplicationState{
		Pending: s.Pending[delivery.KindS3], OldestPending: s.OldestPending[delivery.KindS3], Resyncs: resyncs,
	}, true
}

// transformGauges is the delivery worker as the gauge of name
// transformations reads it (ADR-0044): the rows that wait for the
// transformations of every bucket together, no bucket named - one bucket's is
// GET /buckets/{bucket}/transformations/status. It says something on the
// node that leads only.
type transformGauges struct {
	worker *app.DeliveryWorker
}

// TransformPending implements telemetry.TransformSource.
func (g transformGauges) TransformPending() (uint64, bool) {
	pending, ok := g.worker.TransformPending()
	if !ok {
		return 0, false
	}
	var total uint64
	for _, n := range pending {
		total += n
	}
	return total, true
}

// quotaGauges is the use case of quotas as the gauges of quotas read it:
// counts of buckets, none named. It cannot say below metadata level 5, or
// when the buckets cannot be read.
//
// A summary that was made is shown for quotaGaugesReuse. The probe of the
// telemetry adapter gives a summary the time a scrape waits (two seconds)
// as the deadline of its context, and Summary honours it: a summary that
// takes longer fails, is not shown by that scrape nor by those that follow,
// and leaves nothing held. While every summary takes that long the gauges
// are absent, which CactusFSBucketQuotasUnknown reports.
type quotaGauges struct {
	quotas *app.QuotaService
	clock  ports.Clock

	// mu guards the last summary that was made, and when.
	mu   sync.Mutex
	last telemetry.QuotaState
	at   time.Time
	held bool
}

// QuotaState implements telemetry.QuotaSource.
func (g *quotaGauges) QuotaState(ctx context.Context) (telemetry.QuotaState, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now()
	if g.held && !now.Before(g.at) && now.Sub(g.at) < quotaGaugesReuse {
		return g.last, true
	}
	s, err := g.quotas.Summary(ctx)
	if err != nil {
		// Nothing older than quotaGaugesReuse is shown in its place.
		g.held = false
		return telemetry.QuotaState{}, false
	}
	g.last = telemetry.QuotaState{Set: s.Set, Over90: s.Over90, Full: s.Full, Counting: s.Counting}
	g.at, g.held = now, true
	return g.last, true
}

// driveGauges is this node's drives as the drive gauges read them: by their
// generated IDs, never by where they are.
type driveGauges []*disk.Drive

// DriveStates implements telemetry.DriveSource.
func (g driveGauges) DriveStates() []telemetry.DriveState {
	states := make([]telemetry.DriveState, len(g))
	for i, drive := range g {
		states[i] = telemetry.DriveState{ID: drive.DriveID()}
		if usage, err := drive.Usage(); err == nil {
			states[i].Online, states[i].FreeBytes, states[i].TotalBytes = true, usage.FreeBytes, usage.TotalBytes
		}
	}
	return states
}

// certificateGauge is what replaces the node's certificate as the gauge of
// that certificate's end reads it: the one in use at the scrape, which is
// another after a replacement (ADR-0020).
type certificateGauge struct {
	reloader *nodetls.Reloader
}

// NodeCertificateNotAfter implements telemetry.CertificateSource.
func (g certificateGauge) NodeCertificateNotAfter() (time.Time, bool) {
	return g.reloader.NotAfter(), true
}

// tlsGauges is what replaces one of the node's certificates - the one the
// other nodes are shown, or the one clients are - as the gauges of that
// certificate read it. Nothing it asks waits for a file.
type tlsGauges struct {
	reloader *nodetls.Reloader
}

// TLSState implements telemetry.TLSSource.
func (g tlsGauges) TLSState() telemetry.TLSState {
	state := telemetry.TLSState{
		NotAfter: g.reloader.NotAfter(), Pending: g.reloader.Pending() != "", Refused: map[string]uint64{},
	}
	for _, reason := range nodetls.ReloadRefusals() {
		state.Refused[string(reason)] = g.reloader.Refused(reason)
	}
	return state
}

// handshakeCounts is the node's identity as the count of refused handshakes
// reads it: what it refused on the Raft port and on the connections Raft
// dials. Node RPC's handshakes are gRPC's, and are not in it.
type handshakeCounts struct {
	identity *nodetls.Identity
}

// HandshakesRefused implements telemetry.HandshakeSource.
func (c handshakeCounts) HandshakesRefused() map[string]uint64 {
	counts := map[string]uint64{}
	for _, reason := range nodetls.PeerRefusals() {
		counts[handshakeReason(reason)] += c.identity.PeersRefused(reason)
	}
	return counts
}

// handshakeReason names a refusal of nodetls as the metric does, which has
// the reasons node RPC tells: whichever port a peer was refused on, and
// whoever did the handshake, the same thing has the same name.
func handshakeReason(reason nodetls.PeerRefusal) string {
	switch reason {
	case nodetls.PeerRefusedNoCertificate, nodetls.PeerRefusedUntrusted, nodetls.PeerRefusedIdentity:
		return telemetry.HandshakeCertificate
	case nodetls.PeerRefusedNotAdmitted:
		return telemetry.HandshakeNotAdmitted
	case nodetls.PeerRefusedTimeout:
		return telemetry.HandshakeTimeout
	default:
		return telemetry.HandshakeOther
	}
}

// readyGauge is the health service as the readiness gauge reads it.
type readyGauge struct {
	health *app.HealthService
}

// Ready implements telemetry.ReadinessSource.
func (g readyGauge) Ready(ctx context.Context) bool {
	return g.health.Readiness(ctx).Ready()
}
