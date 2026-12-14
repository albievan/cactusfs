package ports

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/activity"
)

// ActivityPeers asks the other nodes of the cluster about the activities they
// run (PLAN Goal AG): each node holds its own in memory, so a list that shows
// the deployment's asks every node.
type ActivityPeers interface {
	// NodeActivities returns the node's load and its activities, bounded.
	// The error wraps domain.ErrNotSupported when the node is of a release
	// that cannot be asked, domain.ErrUnavailable when it could not be
	// reached; the call returns when ctx ends.
	NodeActivities(ctx context.Context, nodeID string) (activity.NodeReport, error)
	// CancelNodeActivity stops an activity the node runs; by names who
	// stops it, for the record. The caller has authorized the stop. The
	// error wraps domain.ErrEntityNotFound when the node has no such
	// activity.
	CancelNodeActivity(ctx context.Context, nodeID, id, by string) (activity.Activity, error)
}
