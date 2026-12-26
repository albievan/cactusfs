package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// throttleDeps are the ports the throttle's use cases are given, each
// already instrumented.
type throttleDeps struct {
	view       ports.ClusterView
	identities ports.IAMStore
	meta       telemetry.Metadata
	subBuckets ports.SubBucketGetter
	logger     *slog.Logger
}

// openThrottle makes the use cases of request throttling (ADR-0059): the
// settings, read and changed through Raft, and the throttle that admits
// every request of both APIs from this node's copy of them. A node started
// with --throttle-enforce=false lets every request through, and says so.
func (n *node) openThrottle(ctx context.Context, cfg serverConfig, deps throttleDeps) {
	settings := n.telemetry.InstrumentThrottleSettings(n.meta)
	n.throttleSettings = app.NewThrottleSettingsService(app.ThrottleSettingsConfig{
		Store: settings, Authz: n.authorizer, Auditor: n.auditor, Cluster: deps.view,
		Directory: app.ThrottleDirectory{
			Users: deps.identities, Root: deps.meta, Buckets: deps.meta, SubBuckets: deps.subBuckets,
		},
	})
	var peers ports.ThrottlePeers
	if n.rpc != nil {
		peers = n.telemetry.InstrumentThrottlePeers(n.rpc)
	}
	n.throttler = app.NewThrottler(app.ThrottlerConfig{
		Settings: settings, Cluster: deps.view, Timers: systemTimers{}, Enforce: !cfg.ThrottleNotEnforced, NodeID: n.id,
		Peers: peers, Authz: n.authorizer, Logger: deps.logger,
	})
	n.throttle = n.telemetry.InstrumentThrottle(n.throttler)
	n.sharedThrottle.Store(n.throttler)
	if cfg.ThrottleNotEnforced {
		deps.logger.WarnContext(ctx, "throttling is NOT enforced on this node (--throttle-enforce=false): every request is let through "+
			"whatever the throttling settings say")
	}
	// What is in force from the first request: the settings as this node
	// holds them. A node that cannot read them yet enforces none until it
	// can, and tries again every second.
	if err := n.throttler.Refresh(ctx); err != nil {
		deps.logger.WarnContext(ctx, "the throttling settings could not be read yet; none are enforced until they are", slog.Any("error", err))
	}
}

// nodeThrottle is this node's throttle as node RPC serves its status: an
// empty status while the node is starting.
type nodeThrottle struct {
	node *node
}

// LocalStatus implements noderpc.ThrottleSource.
func (t nodeThrottle) LocalStatus(top bool) throttle.NodeStatus {
	if s := t.node.sharedThrottle.Load(); s != nil {
		return s.LocalStatus(top)
	}
	return throttle.NodeStatus{Node: t.node.id, QueuedByScope: map[throttle.Scope]int{}}
}

// systemTimers are the throttle's clock and waits: the real ones.
type systemTimers struct{ systemClock }

// Wait implements ports.Timers.
func (systemTimers) Wait(ctx context.Context, until time.Time) error {
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
