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

// ActivityStore keeps the bulk deletions that survive their node (PLAN AG.11,
// ADR-0041) in the replicated state. Every change after a creation names the
// node that holds the record and the epoch of its claim, and is refused -
// wrapping domain.ErrConflict - when they are no longer the record's. Errors
// wrap domain.ErrUnavailable while a member of a release before metadata
// level 10 remains (nothing is stored then), domain.ErrTooManyRequests beyond
// the bounds of what is under way, domain.ErrInvalidArgument for a record
// that breaks its own, and domain.ErrEntityNotFound for a record not there.
type ActivityStore interface {
	// ActivitiesStored reports whether deletions are stored now: every
	// member applies level 10.
	ActivitiesStored(ctx context.Context) (bool, error)
	// CreateActivity stores a new deletion, running, held by its Owner at
	// epoch 1, with the keys of a delete-keys.
	CreateActivity(ctx context.Context, r activity.Record, keys []string) (activity.Record, error)
	// ClaimActivity gives a record to node: back to its owner, or to
	// another once its lease has run out. fromEpoch is the epoch the node
	// saw.
	ClaimActivity(ctx context.Context, id, node string, fromEpoch uint64) (activity.Record, error)
	// CheckpointActivity records how far the holder has come and renews its
	// lease; the record it returns says whether it was asked to stop.
	CheckpointActivity(ctx context.Context, id, node string, epoch uint64, p activity.Progress) (activity.Record, error)
	// CancelActivity asks a record to stop; one no live owner holds ends at
	// once. Asking one that has ended changes nothing.
	CancelActivity(ctx context.Context, id, by string) (activity.Record, error)
	// EndActivity ends a record, by its holder, and forgets its keys.
	EndActivity(ctx context.Context, id, node string, epoch uint64, final activity.State, reason string, p activity.Progress) (activity.Record, error)
	// GetActivity and ListActivities read the records; ActivityKeys the keys
	// of a delete-keys that goes on. Keys are never part of a record.
	GetActivity(ctx context.Context, id string) (activity.Record, error)
	ListActivities(ctx context.Context) ([]activity.Record, error)
	ActivityKeys(ctx context.Context, id string) ([]string, error)
}
