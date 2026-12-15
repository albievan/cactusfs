package noderpc

import (
	"context"
	"fmt"
	"math"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/albievan/cactusfs/internal/adapters/noderpc/nodev1/cactusfs/node/v1"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
)

// ActivitySource is what a node says of its activities, and how it stops one
// for another node that has authorized its caller (PLAN Goal AG).
type ActivitySource interface {
	Report() activity.NodeReport
	CancelLocal(id, by string) (activity.Activity, error)
}

// Bounds on what crosses the wire of the activity calls.
const (
	// MaxActivities is the number of activities one node sends, and takes
	// from another: the most it keeps under way and finished, and more.
	MaxActivities = activity.MaxPerNode + activity.MaxFinished
	// maxActivityText bounds a bucket name, a prefix, a reason.
	maxActivityText = 1024
)

// Activities implements nodev1.NodeServiceServer. A node that was given no
// source answers as a release without the call does.
func (s *Server) Activities(_ context.Context, _ *nodev1.ActivitiesRequest) (*nodev1.ActivitiesResponse, error) {
	if s.cfg.Activities == nil {
		return nil, status.Error(codes.Unimplemented, "activities are not served by this node")
	}
	report := s.cfg.Activities.Report()
	resp := &nodev1.ActivitiesResponse{Load: loadToWire(report.Load)}
	for i, a := range report.Activities {
		if i == MaxActivities {
			break
		}
		resp.Activities = append(resp.Activities, activityToWire(a))
	}
	return resp, nil
}

// CancelActivity implements nodev1.NodeServiceServer: the node that asked
// has authorized its caller; this one stops what it runs.
func (s *Server) CancelActivity(_ context.Context, req *nodev1.CancelActivityRequest) (*nodev1.CancelActivityResponse, error) {
	if s.cfg.Activities == nil {
		return nil, status.Error(codes.Unimplemented, "activities are not served by this node")
	}
	if !activity.ValidID(req.GetId()) {
		return &nodev1.CancelActivityResponse{Error: toWire(fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound))}, nil
	}
	a, err := s.cfg.Activities.CancelLocal(req.GetId(), clipName(req.GetBy()))
	if err != nil {
		return &nodev1.CancelActivityResponse{Error: toWire(err)}, nil
	}
	return &nodev1.CancelActivityResponse{Activity: activityToWire(a)}, nil
}

// NodeActivities asks a node for its load and its activities
// (ports.ActivityPeers).
func (c *Client) NodeActivities(ctx context.Context, nodeID string) (activity.NodeReport, error) {
	conn, err := c.ready(ctx, nodeID)
	if err != nil {
		return activity.NodeReport{}, fmt.Errorf("noderpc.NodeActivities: %w", err)
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	resp, err := nodev1.NewNodeServiceClient(conn).Activities(ctx, &nodev1.ActivitiesRequest{})
	if err != nil {
		return activity.NodeReport{}, fmt.Errorf("noderpc.NodeActivities: %w", settingsCallError(nodeID, err))
	}
	if err := fromWire(nodeID, resp.GetError()); err != nil {
		return activity.NodeReport{}, fmt.Errorf("noderpc.NodeActivities: %w", err)
	}
	report := activity.NodeReport{Load: loadFromWire(resp.GetLoad())}
	report.Load.Node = nodeID
	for i, a := range resp.GetActivities() {
		if i == MaxActivities {
			break
		}
		got := activityFromWire(a)
		got.Node = nodeID
		report.Activities = append(report.Activities, got)
	}
	return report, nil
}

// CancelNodeActivity stops an activity a node runs (ports.ActivityPeers).
func (c *Client) CancelNodeActivity(ctx context.Context, nodeID, id, by string) (activity.Activity, error) {
	conn, err := c.ready(ctx, nodeID)
	if err != nil {
		return activity.Activity{}, fmt.Errorf("noderpc.CancelNodeActivity: %w", err)
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	resp, err := nodev1.NewNodeServiceClient(conn).CancelActivity(ctx, &nodev1.CancelActivityRequest{Id: id, By: clipName(by)})
	if err != nil {
		return activity.Activity{}, fmt.Errorf("noderpc.CancelNodeActivity: %w", settingsCallError(nodeID, err))
	}
	if err := fromWire(nodeID, resp.GetError()); err != nil {
		return activity.Activity{}, fmt.Errorf("noderpc.CancelNodeActivity: %w", err)
	}
	a := activityFromWire(resp.GetActivity())
	a.Node = nodeID
	return a, nil
}

func loadToWire(l activity.Load) *nodev1.NodeLoad {
	return &nodev1.NodeLoad{
		NodeId: clipName(l.Node), Uploads: wire32(l.Uploads), Downloads: wire32(l.Downloads),
		Budget: wire32(l.Budget), Max: wire32(l.Max),
		Threads: wire32(l.Threads), Connections: wire32(l.Connections),
	}
}

func loadFromWire(l *nodev1.NodeLoad) activity.Load {
	return activity.Load{
		Uploads: count(l.GetUploads()), Downloads: count(l.GetDownloads()), Budget: count(l.GetBudget()), Max: count(l.GetMax()),
		Threads: count(l.GetThreads()), Connections: count(l.GetConnections()),
	}
}

// wire32 is a count as the wire carries it: never below zero, and at most
// what an int32 holds.
func wire32(n int) int32 {
	switch {
	case n <= 0:
		return 0
	case n >= math.MaxInt32:
		return math.MaxInt32
	default:
		return int32(n)
	}
}

// count is a number of the wire that cannot be below zero.
func count(n int32) int { return max(0, int(n)) }

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromUnix(n int64) time.Time {
	if n <= 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func activityToWire(a activity.Activity) *nodev1.Activity {
	out := &nodev1.Activity{
		Id: clipName(a.ID), NodeId: clipName(a.Node), Kind: clipName(string(a.Kind)), Bucket: clip(a.Bucket, maxActivityText),
		Prefix: clip(a.Prefix, maxActivityText), InitiatorUser: clipName(a.Initiator.User),
		InitiatorUserCreatedUnixNano: unix(a.Initiator.UserCreatedAt), InitiatorAccessKeyId: clipName(a.Initiator.AccessKeyID),
		InitiatorVia: clipName(string(a.Initiator.Via)), State: clipName(string(a.State)),
		CreatedUnixNano: unix(a.CreatedAt), StartedUnixNano: unix(a.StartedAt), EndedUnixNano: unix(a.EndedAt),
		Total: a.Total, Listed: a.Listed, Deleted: a.Deleted, Failed: a.Failed, Skipped: a.Skipped,
		StopReason: clip(a.StopReason, maxActivityText), CancelledBy: clipName(a.CancelledBy),
		Threads: wire32(a.Threads), Connections: wire32(a.Connections),
		InitiatorService: clipName(a.Initiator.Service), Bytes: a.Bytes, BytesTotal: a.BytesTotal, Durable: a.Durable,
		Copied: a.Copied, Already: a.Already,
	}
	for i, r := range a.Refusals {
		if i == activity.MaxRefusalReasons {
			break
		}
		out.Refusals = append(out.Refusals, &nodev1.ActivityRefusal{Reason: clip(r.Reason, maxActivityText), Count: r.Count})
	}
	return out
}

// activityFromWire takes what another node said of an activity, bounded and
// with words it does not know taken as what they cannot hurt.
func activityFromWire(a *nodev1.Activity) activity.Activity {
	out := activity.Activity{
		ID: clipName(a.GetId()), Kind: activity.Kind(clipName(a.GetKind())), Bucket: clip(a.GetBucket(), maxActivityText),
		Prefix: clip(a.GetPrefix(), maxActivityText),
		Initiator: activity.Initiator{
			User: clipName(a.GetInitiatorUser()), UserCreatedAt: fromUnix(a.GetInitiatorUserCreatedUnixNano()),
			AccessKeyID: clipName(a.GetInitiatorAccessKeyId()), Via: activity.Via(clipName(a.GetInitiatorVia())),
			Service: clipName(a.GetInitiatorService()),
		},
		State: activity.State(clipName(a.GetState())), CreatedAt: fromUnix(a.GetCreatedUnixNano()),
		StartedAt: fromUnix(a.GetStartedUnixNano()), EndedAt: fromUnix(a.GetEndedUnixNano()),
		Total: max(-1, a.GetTotal()), Listed: max(0, a.GetListed()), Deleted: max(0, a.GetDeleted()), Failed: max(0, a.GetFailed()),
		Skipped: max(0, a.GetSkipped()), StopReason: clip(a.GetStopReason(), maxActivityText), CancelledBy: clipName(a.GetCancelledBy()),
		Threads: count(a.GetThreads()), Connections: count(a.GetConnections()),
		Bytes: max(0, a.GetBytes()), BytesTotal: max(-1, a.GetBytesTotal()), Durable: a.GetDurable(),
		Copied: max(0, a.GetCopied()), Already: max(0, a.GetAlready()),
	}
	for i, r := range a.GetRefusals() {
		if i == activity.MaxRefusalReasons {
			break
		}
		out.Refusals = append(out.Refusals, activity.Refusal{Reason: clip(r.GetReason(), maxActivityText), Count: max(0, r.GetCount())})
	}
	return out
}
