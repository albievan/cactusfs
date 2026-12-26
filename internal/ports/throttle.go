package ports

import (
	"context"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// Level20 is the first metadata level (ADR-0059, entry schema 20) at which
// the deployment's request throttling settings are kept in the replicated
// state. Below it a put is refused with a *BelowLevelError, which wraps
// domain.ErrUnavailable, and nothing is proposed; reads answer the
// built-in settings, which enforce nothing. The first document stored
// makes the state one the release of level 19 does not open: one-way.
const Level20 = 20

// ThrottleSettingsStore keeps the deployment's request throttling settings
// (ADR-0059 item 34): one document, replaced whole. A change is committed
// through Raft before the call returns and carries its audit record in the
// same entry; a record without an actor is not appended.
type ThrottleSettingsStore interface {
	// GetThrottleSettings returns the document, strongly consistent, or
	// throttle.DefaultSettings at revision 0 while none was stored - also
	// below Level20.
	GetThrottleSettings(ctx context.Context) (throttle.Settings, error)
	// LocalThrottleSettings returns the document as this node's own copy
	// of the replicated state holds it now, without a round trip: what
	// admission applies, a moment behind at most. It answers as
	// GetThrottleSettings does while none was stored.
	LocalThrottleSettings(ctx context.Context) (throttle.Settings, error)
	// PutThrottleSettings replaces the document when settings.Revision is
	// the revision stored (CAS) and returns what was stored, at the next
	// revision. The error wraps domain.ErrConflict when the revision
	// moved, throttle.ErrInvalidSettings (domain.ErrInvalidArgument) for
	// a document Settings.Validate refuses and, below Level20, is a
	// *BelowLevelError; nothing is changed then.
	PutThrottleSettings(ctx context.Context, settings throttle.Settings, record audit.Record) (throttle.Settings, error)
}

// Timers is a clock a caller can wait on: the queues of the throttle wait
// for a request's start time on it, and tests move it by hand.
type Timers interface {
	Clock
	// Wait returns nil once the clock reaches until - at once when it has
	// - or ctx's error when ctx ends first.
	Wait(ctx context.Context, until time.Time) error
}

// ThrottlePeers asks the other nodes of the cluster how throttling stands
// on them (ADR-0059 item 31): each node keeps its limiters and queues in
// memory.
type ThrottlePeers interface {
	// NodeThrottleStatus returns the node's status, with its busiest keys
	// when top is set. The error wraps domain.ErrNotSupported when the
	// node is of a release that cannot be asked, domain.ErrUnavailable
	// when it could not be reached; the call returns when ctx ends.
	NodeThrottleStatus(ctx context.Context, nodeID string, top bool) (throttle.NodeStatus, error)
}
