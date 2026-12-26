package noderpc

import (
	"context"
	"fmt"
	"math"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// ThrottleSource is how request throttling stands on this node (ADR-0059).
// *app.Throttler implements it.
type ThrottleSource interface {
	LocalStatus(top bool) throttle.NodeStatus
}

// Bounds on what crosses the wire of the throttle status.
const (
	// MaxThrottleTopKeys is the number of busiest keys one node sends, and
	// takes from another: the ten of each scope.
	MaxThrottleTopKeys = throttle.TopKeysPerScope * 5
	// maxThrottleKey bounds a limiter key: a user, an access key ID, an
	// address, a bucket or a sub-bucket's path.
	maxThrottleKey = 1024
)

var _ ports.ThrottlePeers = (*Client)(nil)

// ThrottleStatus implements nodev1.NodeServiceServer: the node that asked
// has authorized its caller (admin:GetThrottleStatus); this one tells what
// it holds in memory. A node that was given no source answers as a release
// without the call does.
func (s *Server) ThrottleStatus(_ context.Context, req *nodev1.ThrottleStatusRequest) (*nodev1.ThrottleStatusResponse, error) {
	if s.cfg.Throttle == nil {
		return nil, status.Error(codes.Unimplemented, "the throttle status is not served by this node")
	}
	return &nodev1.ThrottleStatusResponse{Status: throttleStatusToWire(s.cfg.Throttle.LocalStatus(req.GetTop()))}, nil
}

// NodeThrottleStatus asks a node how throttling stands on it
// (ports.ThrottlePeers).
func (c *Client) NodeThrottleStatus(ctx context.Context, nodeID string, top bool) (throttle.NodeStatus, error) {
	conn, err := c.ready(ctx, nodeID)
	if err != nil {
		return throttle.NodeStatus{}, fmt.Errorf("noderpc.NodeThrottleStatus: %w", err)
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	resp, err := nodev1.NewNodeServiceClient(conn).ThrottleStatus(ctx, &nodev1.ThrottleStatusRequest{Top: top})
	if err != nil {
		return throttle.NodeStatus{}, fmt.Errorf("noderpc.NodeThrottleStatus: %w", settingsCallError(nodeID, err))
	}
	if err := fromWire(nodeID, resp.GetError()); err != nil {
		return throttle.NodeStatus{}, fmt.Errorf("noderpc.NodeThrottleStatus: %w", err)
	}
	got := throttleStatusFromWire(resp.GetStatus(), top)
	got.Node = nodeID
	return got, nil
}

// wireCount is a counter as the wire carries it: never below zero.
func wireCount(n int64) uint64 { return uint64(max(0, n)) }

// fromWireCount is a counter of the wire, at most what an int64 holds.
func fromWireCount(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

func throttleStatusToWire(n throttle.NodeStatus) *nodev1.ThrottleNodeStatus {
	out := &nodev1.ThrottleNodeStatus{
		Enforcing: n.Enforcing, Enabled: n.Enabled, Revision: n.Revision, Gateways: wire32(n.Gateways),
		Queued: wire32(n.Queued), Capacity: wire32(n.Capacity), QueuedByScope: map[string]int64{},
		Admitted: wireCount(n.Counters.Admitted), AdmittedAfterWait: wireCount(n.Counters.AdmittedAfterWait),
		RefusedQueueOff: wireCount(n.Counters.RefusedQueueOff), RefusedWait: wireCount(n.Counters.RefusedWait),
		RefusedFull: wireCount(n.Counters.RefusedFull), Cancelled: wireCount(n.Counters.Cancelled),
		WaitP50Ms: max(0, n.WaitP50.Milliseconds()), WaitP95Ms: max(0, n.WaitP95.Milliseconds()), WaitMaxMs: max(0, n.WaitMax.Milliseconds()),
		Limiters: wire32(n.Limiters), Overflow: n.Overflow,
	}
	for scope, queued := range n.QueuedByScope {
		out.QueuedByScope[scope.String()] = int64(max(0, queued))
	}
	for i, k := range n.Top {
		if i == MaxThrottleTopKeys {
			break
		}
		out.Top = append(out.Top, &nodev1.ThrottleTopKey{
			Scope: k.Scope.String(), Key: clip(k.Key, maxThrottleKey), Requests: wireCount(k.Requests), Queued: wire32(k.Queued),
		})
	}
	return out
}

// throttleStatusFromWire takes what another node said of its throttle,
// bounded; a scope it names that this release does not know is left out.
func throttleStatusFromWire(n *nodev1.ThrottleNodeStatus, top bool) throttle.NodeStatus {
	out := throttle.NodeStatus{
		Enforcing: n.GetEnforcing(), Enabled: n.GetEnabled(), Revision: n.GetRevision(), Gateways: count(n.GetGateways()),
		Queued: count(n.GetQueued()), Capacity: count(n.GetCapacity()), QueuedByScope: map[throttle.Scope]int{},
		Counters: throttle.Counters{
			Admitted: fromWireCount(n.GetAdmitted()), AdmittedAfterWait: fromWireCount(n.GetAdmittedAfterWait()),
			RefusedQueueOff: fromWireCount(n.GetRefusedQueueOff()), RefusedWait: fromWireCount(n.GetRefusedWait()),
			RefusedFull: fromWireCount(n.GetRefusedFull()), Cancelled: fromWireCount(n.GetCancelled()),
		},
		WaitP50: millis(n.GetWaitP50Ms()), WaitP95: millis(n.GetWaitP95Ms()), WaitMax: millis(n.GetWaitMaxMs()),
		Limiters: count(n.GetLimiters()), Overflow: n.GetOverflow(),
	}
	for name, queued := range n.GetQueuedByScope() {
		if scope, err := throttle.ParseScope(name); err == nil {
			out.QueuedByScope[scope] = int(min(max(0, queued), math.MaxInt32))
		}
	}
	if top {
		out.Top = []throttle.TopKey{}
	}
	for i, k := range n.GetTop() {
		if i == MaxThrottleTopKeys || !top {
			break
		}
		scope, err := throttle.ParseScope(k.GetScope())
		if err != nil {
			continue
		}
		out.Top = append(out.Top, throttle.TopKey{
			Scope: scope, Key: clip(k.GetKey(), maxThrottleKey), Requests: fromWireCount(k.GetRequests()), Queued: count(k.GetQueued()),
		})
	}
	return out
}

// maxThrottleWait bounds a wait of the wire: the longest wait a queue
// allows, and more.
const maxThrottleWait = time.Hour

// millis is a wait of the wire in milliseconds, bounded.
func millis(ms int64) time.Duration {
	return time.Duration(min(max(ms, 0), int64(maxThrottleWait/time.Millisecond))) * time.Millisecond
}
