package ports

import (
	"context"
	"time"
)

// TransformStatus is how the name transformations of one bucket stand
// (ADR-0044), as the node that leads the metadata group has them in memory
// since it came to lead, with the count the metadata keeps of rows lost.
// Neither a key, a name nor the words of an error are part of it.
type TransformStatus struct {
	// Bucket is the source bucket, whose rules are applied.
	Bucket string
	// State is DeliveryOK, DeliveryRetrying or DeliveryStalled - the
	// last when a row has failed so many times in a row that somebody has
	// to look - or a word of a newer release.
	State string
	// Pending counts the rows of the outbox for the bucket's
	// transformations that are not yet acknowledged.
	Pending uint64
	// OldestPendingAt is when the oldest of them was made; zero when
	// nothing waits.
	OldestPendingAt time.Time
	// LastSuccessAt is when a row was last done with; zero when none was
	// since this node came to lead.
	LastSuccessAt time.Time
	// Copied counts the copies made, Already the copies found made
	// before, since this node came to lead; Skipped and Failed as well.
	// Those of Run now are counted in its activity, not here.
	Copied, Already uint64
	// Skipped counts, by reason (the words of app.TransformReason), the
	// objects a rule did not copy and will not try again.
	Skipped map[string]uint64
	// Failed counts the attempts that failed and were tried again.
	Failed uint64
	// Lost counts the rows dropped at the bound of the outbox before they
	// were applied, as the metadata counts them (delivery.Cursor.Lost).
	Lost uint64
	// LastErrorClass says in a fixed word what the last failure was -
	// "unavailable", "timeout", "integrity", "key_unavailable",
	// "unsupported_format", "internal", or a word of a newer release -
	// and is empty when the last attempt succeeded. Never the words of an
	// error.
	LastErrorClass string
}

// Stalled reports whether the transformations are held at a row that keeps
// failing: somebody has to act.
func (s TransformStatus) Stalled() bool {
	return s.State == DeliveryStalled
}

// TransformStatusReader asks the node that leads the metadata group how the
// transformations of a bucket stand. Only that node applies them, so only it
// can say; nothing is kept of the answer.
type TransformStatusReader interface {
	// TransformStatus returns how the transformations of a bucket stand.
	// The error wraps domain.ErrEntityNotFound when the bucket has none,
	// and otherwise as DeliveryStatusReader.DeliveryStatus's does:
	// domain.ErrNotSupported, context.DeadlineExceeded,
	// domain.ErrUnavailable - or domain.ErrNotLeader, asked of a node
	// that does not lead.
	TransformStatus(ctx context.Context, bucket string) (TransformStatus, error)
}
